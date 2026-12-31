-- PostgreSQL database dump

-- Name: pgcrypto; Type: EXTENSION; Schema: -; Owner: -

CREATE EXTENSION IF NOT EXISTS pgcrypto WITH SCHEMA public;

-- Name: account_members_add_owner(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.account_members_add_owner() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    INSERT INTO account_members (account_id, user_id, role, created_at, updated_at)
    VALUES (NEW.id, NEW.owner_id, 'owner', NEW.created_at, now())
    ON CONFLICT DO NOTHING;
    RETURN NEW;
END
$$;

-- Name: audit_attestation_url_set(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.audit_attestation_url_set() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.image_attestation_rekor_url IS NOT NULL THEN
    INSERT INTO audit_log
      (tenant_id, action, actor, resource_type, resource_id, correlation_id, metadata)
    VALUES
      (NEW.tenant_id,
       'release.attestation_url_set',
       'system:release-attestation',
       'release',
       NEW.id,
       NEW.correlation_id,
       jsonb_build_object(
         'rekor_url',  NEW.image_attestation_rekor_url,
         'build_id',   NEW.build_id,
         'project_id', NEW.project_id,
         'environment', NEW.environment));
  END IF;
  RETURN NEW;
END;
$$;

-- Name: audit_log_prevent_mutation(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.audit_log_prevent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
  v_pruner_bypass TEXT;
BEGIN
  -- T7.3: allow controlled DELETE by the audit_log_pruner service
  -- when it sets `SET LOCAL loop_runtime.audit_pruner = 'true'` inside a
  -- transaction. Any other caller (psql, app code, runaway query)
  -- has NULL or empty here and falls through to the EXCEPTION.
  v_pruner_bypass := current_setting('loop_runtime.audit_pruner', true);
  IF TG_OP = 'DELETE' AND v_pruner_bypass = 'true' THEN
    RETURN OLD;
  END IF;
  RAISE EXCEPTION 'audit_log is append-only: % not allowed', TG_OP;
  RETURN NULL;
END;
$$;

-- Name: audit_sensitive_mutation(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.audit_sensitive_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
  v_tenant_id TEXT;
  v_resource_id TEXT;
BEGIN
  IF TG_OP = 'DELETE' THEN
    v_tenant_id := OLD.tenant_id;
  ELSE
    v_tenant_id := NEW.tenant_id;
  END IF;

  IF TG_OP = 'DELETE' THEN
    IF TG_TABLE_NAME IN ('secrets', 'preview_environments') THEN
      v_resource_id := OLD.id;
    ELSE
      v_resource_id := OLD.tenant_id || ':' || OLD.user_id;
    END IF;
  ELSE
    IF TG_TABLE_NAME IN ('secrets', 'preview_environments') THEN
      v_resource_id := NEW.id;
    ELSE
      v_resource_id := NEW.tenant_id || ':' || NEW.user_id;
    END IF;
  END IF;

  INSERT INTO audit_log (tenant_id, action, actor, resource_type, resource_id, correlation_id, metadata)
  VALUES (
    v_tenant_id, TG_OP,
    COALESCE(current_setting('app.current_user', true), 'system'),
    TG_TABLE_NAME, v_resource_id,
    current_setting('app.correlation_id', true),
    jsonb_build_object('trigger', true, 'table', TG_TABLE_NAME, 'op', TG_OP)
  );

  IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
  RETURN NEW;
END;
$$;

-- Name: custom_domains_notify_work(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.custom_domains_notify_work() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.status IN ('verified', 'removing')
       AND (TG_OP = 'INSERT' OR OLD.status IS DISTINCT FROM NEW.status) THEN
        PERFORM pg_notify('loop_runtime_domain_work', NEW.domain);
    END IF;
    RETURN NULL;
END
$$;

-- Name: delivery_acknowledge_command(text, uuid, uuid, text, bigint, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_acknowledge_command(p_cell_id text, p_id uuid, p_claim_id uuid, p_resource_uid text, p_generation bigint, p_snapshot_digest text) RETURNS text
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $_$
DECLARE
    cmd public.delivery_commands;
    st  public.delivery_cell_states;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_acknowledge_command');
    IF num_nulls(p_cell_id, p_id, p_claim_id, p_resource_uid, p_generation, p_snapshot_digest) > 0 THEN
        RAISE EXCEPTION 'delivery_acknowledge_command takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_resource_uid = '' OR octet_length(p_resource_uid) > 128 OR p_generation < 1
       OR p_snapshot_digest !~ '^[0-9a-f]{64}$' THEN
        RAISE EXCEPTION 'delivery_acknowledge_command: an empty UID or one above 128 bytes, a generation below 1, or a digest that is not hex SHA-256'
            USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO cmd FROM public.delivery_commands c
    WHERE c.id = p_id AND c.cell_id = p_cell_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RETURN 'not_current';
    END IF;
    IF COALESCE(cmd.claim_id = p_claim_id AND cmd.state = 'acknowledged', false) THEN
        IF COALESCE(cmd.acked_resource_uid = p_resource_uid AND cmd.acked_generation = p_generation
                    AND cmd.acked_snapshot_digest = p_snapshot_digest, false) THEN
            RETURN 'replayed';
        END IF;
        RETURN 'not_current';
    END IF;
    IF COALESCE(cmd.claim_id = p_claim_id AND cmd.state = 'blocked', false) THEN
        RETURN 'diverged';
    END IF;
    cmd := public.delivery_current_claim(p_cell_id, p_id, p_claim_id);
    IF cmd.id IS NULL THEN
        RETURN 'not_current';
    END IF;
    IF cmd.kind <> 'apply' THEN
        RETURN 'not_apply';
    END IF;
    IF p_snapshot_digest IS DISTINCT FROM cmd.snapshot_digest THEN
        UPDATE public.delivery_commands c
        SET state = 'blocked', completed_at = clock_timestamp(), updated_at = clock_timestamp(),
            last_error = format('the cell holds digest %s under revision %s, not %s',
                p_snapshot_digest, cmd.revision, cmd.snapshot_digest)
        WHERE c.id = p_id;
        RETURN 'diverged';
    END IF;
    IF EXISTS (SELECT 1 FROM public.delivery_retired_uids r
               WHERE r.environment_uid = cmd.environment_uid AND r.cell_id = cmd.cell_id
                 AND r.resource_uid = p_resource_uid) THEN
        RETURN 'uid_retired';
    END IF;

    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = cmd.environment_uid AND s.cell_id = cmd.cell_id
    FOR UPDATE;
    IF NOT FOUND THEN
        INSERT INTO public.delivery_cell_states (environment_uid, cell_id, tenant_id, acked_resource_uid,
            acked_epoch, acked_revision, updated_at)
        VALUES (cmd.environment_uid, cmd.cell_id, cmd.tenant_id, p_resource_uid,
            cmd.placement_epoch, cmd.revision, clock_timestamp());
    ELSE
        IF st.acked_resource_uid <> p_resource_uid THEN
            INSERT INTO public.delivery_retired_uids (environment_uid, cell_id, tenant_id, resource_uid)
            VALUES (cmd.environment_uid, cmd.cell_id, cmd.tenant_id, st.acked_resource_uid)
            ON CONFLICT DO NOTHING;
        END IF;
        -- The key and the UID move, the version moves and the status of the old key goes
        -- (StatusVersion Ack), even when the key read back is the one held: a status sent
        -- at the old version was read before this acknowledgement.
        UPDATE public.delivery_cell_states s
        SET acked_resource_uid = p_resource_uid, acked_epoch = cmd.placement_epoch,
            acked_revision = cmd.revision, status_version = s.status_version + 1,
            status_uid = NULL, status_epoch = NULL, status_revision = NULL,
            status_generation = NULL, status_observed_generation = NULL, status_ready = false,
            status_digest = NULL, status_received_at = NULL, status_base_version = NULL,
            status_components = NULL,
            updated_at = clock_timestamp()
        WHERE s.environment_uid = cmd.environment_uid AND s.cell_id = cmd.cell_id;
    END IF;
    -- The claim stays on the acknowledged command, so the same reply sent again is recognised.
    UPDATE public.delivery_commands c
    SET state = 'acknowledged', acked_resource_uid = p_resource_uid, acked_generation = p_generation,
        acked_snapshot_digest = p_snapshot_digest, completed_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE c.id = p_id;
    RETURN 'acknowledged';
END
$_$;

-- Name: delivery_activation_effects_of_a_succeeded_deploy(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_activation_effects_of_a_succeeded_deploy() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
BEGIN
    PERFORM 1 FROM public.delivery_operations o
    WHERE o.environment_uid = NEW.environment_uid AND o.operation_id = NEW.operation_id
      AND o.tenant_id = NEW.tenant_id AND o.release_id = NEW.release_id
      AND o.operation_kind = 'deploy' AND o.state = 'succeeded';
    IF NOT FOUND THEN
        RAISE EXCEPTION 'operation % of environment % is no deploy of release % that succeeded, so it has no activation effects',
            NEW.operation_id, NEW.environment_uid, NEW.release_id USING ERRCODE = 'LD038';
    END IF;
    RETURN NEW;
END
$$;

-- Name: delivery_revisions; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.delivery_revisions (
    environment_uid uuid NOT NULL,
    revision bigint NOT NULL,
    tenant_id text NOT NULL,
    placement_epoch bigint NOT NULL,
    cell_id text NOT NULL,
    operation_id uuid NOT NULL,
    operation_kind text NOT NULL,
    request_digest text NOT NULL,
    snapshot bytea NOT NULL,
    snapshot_digest text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT delivery_revisions_operation_id_check CHECK ((operation_id <> '00000000-0000-0000-0000-000000000000'::uuid)),
    CONSTRAINT delivery_revisions_operation_kind_check CHECK ((operation_kind = ANY (ARRAY['deploy'::text, 'rollback'::text, 'promote'::text, 'scale'::text, 'domain'::text, 'pause'::text, 'resume'::text, 'remove_app'::text, 'compensation'::text, 'move'::text, 'delete'::text, 'run_definition'::text]))),
    CONSTRAINT delivery_revisions_placement_epoch_check CHECK ((placement_epoch >= 1)),
    CONSTRAINT delivery_revisions_request_digest_check CHECK ((request_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT delivery_revisions_revision_check CHECK ((revision >= 1)),
    CONSTRAINT delivery_revisions_snapshot_digest CHECK ((snapshot_digest = encode(sha256(snapshot), 'hex'::text)))
);

ALTER TABLE ONLY public.delivery_revisions FORCE ROW LEVEL SECURITY;

-- Name: delivery_append_revision(uuid, uuid, text, text, bytea); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_append_revision(p_environment_uid uuid, p_operation_id uuid, p_operation_kind text, p_request_digest text, p_snapshot bytea) RETURNS public.delivery_revisions
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    env public.delivery_environments;
    rev public.delivery_revisions;
BEGIN
    UPDATE public.delivery_environments e
    SET last_revision = e.last_revision + 1,
        inflight_operation_id = p_operation_id, inflight_operation_kind = p_operation_kind
    WHERE e.environment_uid = p_environment_uid
    RETURNING * INTO env;

    INSERT INTO public.delivery_revisions (environment_uid, revision, tenant_id, placement_epoch, cell_id,
        operation_id, operation_kind, request_digest, snapshot, snapshot_digest)
    VALUES (env.environment_uid, env.last_revision, env.tenant_id, env.placement_epoch, env.cell_id,
        p_operation_id, p_operation_kind, p_request_digest, p_snapshot, encode(sha256(p_snapshot), 'hex'))
    RETURNING * INTO rev;

    -- The cell must never be handed the older command again; the guard trigger drops its
    -- claim. A pending command with a key at or above the new one stays, and the new
    -- command then collides with it on the one-pending index.
    UPDATE public.delivery_commands c
    SET state = 'superseded', completed_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE c.environment_uid = env.environment_uid AND c.cell_id = env.cell_id
      AND c.state = 'pending'
      AND (c.placement_epoch, c.revision) < (env.placement_epoch, env.last_revision);

    INSERT INTO public.delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
        revision_cell_id, kind, snapshot_digest, next_attempt_at)
    VALUES (env.tenant_id, env.environment_uid, env.cell_id, env.placement_epoch, env.last_revision,
        env.cell_id, 'apply', rev.snapshot_digest, clock_timestamp());
    RETURN rev;
END
$$;

-- Name: delivery_begin_operation(text, uuid, uuid, text, text, bytea, text, uuid, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_begin_operation(p_tenant_id text, p_environment_uid uuid, p_operation_id uuid, p_operation_kind text, p_request_digest text, p_snapshot bytea, p_release_id text, p_source_environment_uid uuid, p_correlation_id text) RETURNS TABLE(replayed boolean, environment_uid uuid, revision bigint, placement_epoch bigint, cell_id text, operation_id uuid, operation_kind text, request_digest text, snapshot_digest text)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
#variable_conflict use_column
DECLARE
    rev RECORD;
    op  public.delivery_operations;
BEGIN
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id, p_operation_kind, p_request_digest,
                 p_snapshot, p_release_id) > 0 THEN
        RAISE EXCEPTION 'delivery_begin_operation takes no NULL argument but the source and the correlation'
            USING ERRCODE = 'LD006';
    END IF;
    IF p_operation_kind NOT IN ('deploy', 'rollback', 'promote') THEN
        RAISE EXCEPTION 'delivery_begin_operation does not start operation kind %', p_operation_kind
            USING ERRCODE = 'LD005';
    END IF;
    IF p_release_id = '' OR octet_length(p_release_id) > 128
       OR (p_operation_kind = 'promote') <> (p_source_environment_uid IS NOT NULL)
       OR p_source_environment_uid = p_environment_uid
       OR octet_length(p_correlation_id) > 128 THEN
        RAISE EXCEPTION 'delivery_begin_operation: an empty or long release ID, a source for a kind other than promote or none for a promote, or a long correlation ID'
            USING ERRCODE = 'LD006';
    END IF;

    SELECT * INTO rev FROM public.delivery_record_revision(p_tenant_id, p_environment_uid, p_operation_id,
        p_operation_kind, p_request_digest, p_snapshot);

    IF rev.replayed THEN
        SELECT * INTO op FROM public.delivery_operations o
        WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id;
        IF NOT COALESCE(FOUND AND op.release_id = p_release_id
                        AND op.source_environment_uid IS NOT DISTINCT FROM p_source_environment_uid, false) THEN
            RAISE EXCEPTION 'operation % of environment % recorded another release or source',
                p_operation_id, p_environment_uid USING ERRCODE = 'LD002';
        END IF;
    ELSE
        IF (SELECT e.configuration_version FROM public.delivery_environments e
            WHERE e.environment_uid = p_environment_uid) <> 0 THEN
            RAISE EXCEPTION 'environment % had a change of configuration: operation % is asked for with delivery_request_operation',
                p_environment_uid, p_operation_id USING ERRCODE = 'LD039';
        END IF;
        IF p_source_environment_uid IS NOT NULL AND NOT EXISTS (
            SELECT 1 FROM public.delivery_environments s
            WHERE s.environment_uid = p_source_environment_uid AND s.tenant_id = p_tenant_id) THEN
            RAISE EXCEPTION 'source environment % is not in tenant %', p_source_environment_uid, p_tenant_id
                USING ERRCODE = 'LD001';
        END IF;
        INSERT INTO public.delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
            revision, release_id, source_environment_uid, correlation_id, rendered_configuration)
        VALUES (p_environment_uid, p_operation_id, p_tenant_id, p_operation_kind, rev.revision, p_release_id,
            p_source_environment_uid, NULLIF(p_correlation_id, ''), '{}');
    END IF;
    RETURN QUERY SELECT rev.replayed, rev.environment_uid, rev.revision, rev.placement_epoch, rev.cell_id,
        rev.operation_id, rev.operation_kind, rev.request_digest, rev.snapshot_digest;
END
$$;

-- Name: delivery_begin_restore(bigint, boolean); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_begin_restore(p_restore_generation bigint, p_history_complete boolean) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    newest BIGINT;
    deadline TIMESTAMPTZ;
BEGIN
    IF num_nulls(p_restore_generation, p_history_complete) > 0 THEN
        RAISE EXCEPTION 'delivery_begin_restore takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION 'delivery_begin_restore runs under READ COMMITTED, not %', current_setting('transaction_isolation')
            USING ERRCODE = 'LD022';
    END IF;
    -- One restore at a time, alone on the three tables, and never waiting while it holds
    -- part of them.
    deadline := clock_timestamp() + interval '5 minutes';
    LOOP
        BEGIN
            LOCK TABLE public.delivery_restores, public.delivery_environments, public.delivery_commands
                IN EXCLUSIVE MODE NOWAIT;
            EXIT;
        EXCEPTION WHEN lock_not_available THEN
            IF clock_timestamp() > deadline THEN
                RAISE EXCEPTION 'delivery_begin_restore could not take the delivery tables alone in 5 minutes'
                    USING ERRCODE = 'lock_not_available';
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
    SELECT COALESCE(max(r.restore_generation), 1) INTO newest FROM public.delivery_restores r;
    IF p_restore_generation <= newest THEN
        RAISE EXCEPTION 'restore generation % is not above the newest recorded, %', p_restore_generation, newest
            USING ERRCODE = 'LD021';
    END IF;
    INSERT INTO public.delivery_restores (restore_generation, history_complete)
    VALUES (p_restore_generation, p_history_complete);
    PERFORM set_config('loop_runtime.delivery_restore', 'on', true);
    UPDATE public.delivery_environments e
    SET recovery_mode = CASE WHEN p_history_complete THEN 'recovering' ELSE 'recovery_required' END
    WHERE e.deleted_at IS NULL;
    UPDATE public.delivery_commands c
    SET state = 'superseded', completed_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE c.state = 'pending';
    PERFORM set_config('loop_runtime.delivery_restore', 'off', true);
END
$$;

-- Name: delivery_cancel(text, uuid, uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_cancel(p_tenant_id text, p_environment_uid uuid, p_operation_id uuid) RETURNS TABLE(outcome text, operation_id uuid, revision bigint, reason text)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;
    op  public.delivery_operations;
    h   UUID;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_cancel');
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id) > 0 THEN
        RAISE EXCEPTION 'delivery_cancel takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not in tenant %', p_environment_uid, p_tenant_id
            USING ERRCODE = 'LD001';
    END IF;
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no cancellation until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'operation % is unknown to environment %', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD030';
    END IF;
    IF public.delivery_is_configuration_kind(op.operation_kind) THEN
        RAISE EXCEPTION 'operation % of environment % is a % change, which is never cancelled: a newer change of its kind replaces it',
            p_operation_id, p_environment_uid, op.operation_kind USING ERRCODE = 'LD005';
    END IF;
    IF op.state = 'pending' THEN
        PERFORM 1 FROM public.delivery_operations o
        WHERE o.environment_uid = p_environment_uid AND o.state = 'pending' AND o.folded_into_operation_id = op.operation_id
        ORDER BY o.operation_id
        FOR UPDATE;
        SELECT o.operation_id INTO h FROM public.delivery_operations o
        WHERE o.environment_uid = p_environment_uid AND o.state = 'pending' AND o.folded_into_operation_id = op.operation_id
        ORDER BY o.configuration_seq DESC LIMIT 1;
        UPDATE public.delivery_environments e SET pending_operation_id = NULL
        WHERE e.environment_uid = p_environment_uid;
        PERFORM public.delivery_record_operation_end(p_tenant_id, p_environment_uid, p_operation_id,
            'cancelled', 'CANCELLED_BY_USER', '', NULL, NULL);
        -- Its changes wait as a set of their own, the newest carrying it.
        IF h IS NOT NULL THEN
            UPDATE public.delivery_operations o
            SET folded_into_operation_id = CASE WHEN o.operation_id = h THEN NULL ELSE h END
            WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
              AND o.folded_into_operation_id = op.operation_id;
            UPDATE public.delivery_environments e SET pending_operation_id = h
            WHERE e.environment_uid = p_environment_uid;
        END IF;
        RETURN QUERY SELECT 'cancelled'::text, op.operation_id, NULL::bigint, ''::text;
        RETURN;
    END IF;
    IF env.inflight_operation_id IS DISTINCT FROM p_operation_id THEN
        RETURN QUERY SELECT 'stale'::text, op.operation_id, op.revision, format('the operation ended as %s', op.state);
        RETURN;
    END IF;
    -- The operation that waits, before the commands: the finish below starts it.
    PERFORM 1 FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.state = 'pending' AND o.folded_into_operation_id IS NULL
    FOR UPDATE;
    -- A starting operation has no command; the command of a revision not acknowledged yet is
    -- not delivered any more (000107).
    UPDATE public.delivery_commands c
    SET state = 'superseded', completed_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE c.environment_uid = p_environment_uid AND c.revision = op.revision AND c.state = 'pending';
    PERFORM public.delivery_finish_operation(p_tenant_id, p_environment_uid, p_operation_id, op.revision,
        'cancelled', 'CANCELLED_BY_USER', '', NULL);
    RETURN QUERY SELECT 'cancelled'::text, op.operation_id, op.revision, ''::text;
END
$$;

-- Name: delivery_candidate_outcomes(text, uuid[], bigint[], bigint[]); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_candidate_outcomes(p_cell_id text, p_environment_uids uuid[], p_placement_epochs bigint[], p_revisions bigint[]) RETURNS TABLE(outcome text, active_revision bigint)
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
#variable_conflict use_column
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_candidate_outcomes');
    IF num_nulls(p_cell_id, p_environment_uids, p_placement_epochs, p_revisions) > 0
       OR array_position(p_environment_uids, NULL) IS NOT NULL
       OR array_position(p_placement_epochs, NULL) IS NOT NULL
       OR array_position(p_revisions, NULL) IS NOT NULL THEN
        RAISE EXCEPTION 'delivery_candidate_outcomes takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF cardinality(p_placement_epochs) <> cardinality(p_environment_uids)
       OR cardinality(p_revisions) <> cardinality(p_environment_uids) THEN
        RAISE EXCEPTION 'delivery_candidate_outcomes: % environments, % epochs and % revisions',
            cardinality(p_environment_uids), cardinality(p_placement_epochs), cardinality(p_revisions)
            USING ERRCODE = 'LD006';
    END IF;
    IF cardinality(p_environment_uids) > 1000 THEN
        RAISE EXCEPTION 'delivery_candidate_outcomes: % environments, above 1000', cardinality(p_environment_uids)
            USING ERRCODE = 'LD006';
    END IF;
    IF EXISTS (SELECT 1 FROM unnest(p_placement_epochs, p_revisions) AS c(epoch, revision)
               WHERE c.epoch < 0 OR c.revision < 0) THEN
        RAISE EXCEPTION 'delivery_candidate_outcomes: an epoch or a revision below 0' USING ERRCODE = 'LD006';
    END IF;
    RETURN QUERY
    SELECT CASE
               WHEN r.environment_uid IS NULL THEN 'none'
               WHEN r.placement_epoch <> u.epoch THEN 'superseded'
               -- A revision recorded without an operation (000092) ends by its settlement,
               -- which activates nothing: in flight until then, superseded once a later
               -- revision of the environment is recorded, and none in between.
               WHEN o.environment_uid IS NULL AND e.inflight_operation_id = r.operation_id THEN 'in_flight'
               WHEN o.environment_uid IS NULL AND EXISTS (
                   SELECT 1 FROM public.delivery_revisions later
                   WHERE later.environment_uid = r.environment_uid AND later.revision > r.revision) THEN 'superseded'
               WHEN o.environment_uid IS NULL THEN 'none'
               ELSE o.state
           END::text,
           CASE WHEN r.environment_uid IS NULL THEN 0 ELSE COALESCE(e.active_revision, 0) END::bigint
    FROM unnest(p_environment_uids, p_placement_epochs, p_revisions) WITH ORDINALITY AS u(environment_uid, epoch, revision, n)
    LEFT JOIN public.delivery_revisions r
      ON r.environment_uid = u.environment_uid AND r.revision = u.revision AND r.cell_id = p_cell_id
    LEFT JOIN public.delivery_operations o
      ON o.environment_uid = r.environment_uid AND o.operation_id = r.operation_id
    LEFT JOIN public.delivery_environments e
      ON e.environment_uid = r.environment_uid
    ORDER BY u.n;
END
$$;

-- Name: delivery_claim_commands(text, double precision, integer); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_claim_commands(p_cell_id text, p_lease_seconds double precision, p_batch integer) RETURNS TABLE(id uuid, tenant_id text, environment_uid uuid, cell_id text, placement_epoch bigint, revision bigint, kind text, snapshot_digest text, claim_id uuid, claim_expires_at timestamp with time zone, attempts integer, operation_id uuid, operation_kind text, snapshot bytea, restore_generation bigint)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
#variable_conflict use_column
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_claim_commands');
    IF num_nulls(p_cell_id, p_lease_seconds, p_batch) > 0 THEN
        RAISE EXCEPTION 'delivery_claim_commands takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_lease_seconds <= 0 OR p_batch <= 0 THEN
        RAISE EXCEPTION 'a claim needs a positive lease and batch, got % s and %', p_lease_seconds, p_batch
            USING ERRCODE = 'LD006';
    END IF;
    RETURN QUERY
    UPDATE public.delivery_commands c
    SET claim_id = gen_random_uuid(),
        claim_expires_at = t.expires_at,
        next_attempt_at = t.expires_at,
        attempts = c.attempts + 1,
        updated_at = clock_timestamp()
    FROM public.delivery_revisions r,
        (SELECT clock_timestamp() + make_interval(secs => p_lease_seconds) AS expires_at) t,
        (SELECT COALESCE(max(x.restore_generation), 1) AS restore_generation FROM public.delivery_restores x) g
    WHERE r.environment_uid = c.environment_uid AND r.revision = c.revision
      AND c.id = ANY(ARRAY(
        SELECT d.id FROM public.delivery_commands d
        WHERE d.cell_id = p_cell_id AND d.state = 'pending'
          AND d.next_attempt_at <= clock_timestamp()
          AND (d.claim_id IS NULL OR d.claim_expires_at <= clock_timestamp())
        ORDER BY d.next_attempt_at, d.id
        LIMIT p_batch
        FOR UPDATE SKIP LOCKED
      ))
    RETURNING c.id, c.tenant_id, c.environment_uid, c.cell_id, c.placement_epoch, c.revision,
        c.kind, c.snapshot_digest, c.claim_id, c.claim_expires_at, c.attempts,
        r.operation_id, r.operation_kind, r.snapshot, g.restore_generation;
END
$$;

-- Name: delivery_claim_ended_rollbacks(integer); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_claim_ended_rollbacks(p_batch integer) RETURNS TABLE(tenant_id text, environment text, status text)
    LANGUAGE sql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    UPDATE public.rollbacks b SET counted_at = clock_timestamp()
    WHERE b.id IN (
        SELECT r.id FROM public.rollbacks r
        WHERE r.operation_id IS NOT NULL AND r.counted_at IS NULL AND r.status <> 'IN_PROGRESS'
        ORDER BY r.finished_at, r.id
        LIMIT p_batch
        FOR UPDATE SKIP LOCKED)
    RETURNING b.tenant_id, b.environment, b.status;
$$;

-- Name: delivery_commands_guard(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_commands_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.state <> 'pending' THEN
        RAISE EXCEPTION 'delivery command % is % and never changes again', OLD.id, OLD.state
            USING ERRCODE = 'check_violation';
    END IF;
    IF (NEW.id, NEW.tenant_id, NEW.environment_uid, NEW.cell_id, NEW.placement_epoch, NEW.revision,
        NEW.revision_cell_id, NEW.kind, NEW.snapshot_digest)
       IS DISTINCT FROM
       (OLD.id, OLD.tenant_id, OLD.environment_uid, OLD.cell_id, OLD.placement_epoch, OLD.revision,
        OLD.revision_cell_id, OLD.kind, OLD.snapshot_digest) THEN
        RAISE EXCEPTION 'delivery command % keeps its identity and key', OLD.id
            USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.attempts < OLD.attempts THEN
        RAISE EXCEPTION 'delivery command % attempts only grow (% to %)', OLD.id, OLD.attempts, NEW.attempts
            USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.state IN ('superseded', 'failed') THEN
        NEW.claim_id := NULL;
        NEW.claim_expires_at := NULL;
    END IF;
    RETURN NEW;
END
$$;

-- Name: delivery_commands_restore_fence(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_commands_restore_fence() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    mode TEXT;
BEGIN
    SELECT e.recovery_mode INTO mode FROM public.delivery_environments e
    WHERE e.environment_uid = NEW.environment_uid
    FOR SHARE;
    IF mode IS DISTINCT FROM 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no command until recovery ends', NEW.environment_uid, COALESCE(mode, 'no visible row')
            USING ERRCODE = 'LD020';
    END IF;
    RETURN NEW;
END
$$;

-- Name: delivery_commands_retirement_not_failed(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_commands_retirement_not_failed() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.delivery_deletions d
               WHERE d.environment_uid = NEW.environment_uid AND d.revision = NEW.revision) THEN
        RAISE EXCEPTION 'retirement % of the deletion of environment % ends only by its confirmation',
            NEW.id, NEW.environment_uid USING ERRCODE = 'LD043';
    END IF;
    RETURN NEW;
END
$$;

-- Name: delivery_component_is_whole(jsonb); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_component_is_whole(c jsonb) RETURNS boolean
    LANGUAGE sql IMMUTABLE
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $_$
    SELECT jsonb_typeof(c) = 'object'
       AND (SELECT count(*) FROM jsonb_object_keys(c)) = 7
       AND c ?& ARRAY['name', 'role', 'epoch', 'revision', 'generation', 'state', 'reason']
       AND jsonb_typeof(c->'name') = 'string' AND (c->>'name') ~ '^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$'
       AND jsonb_typeof(c->'role') = 'string' AND (c->>'role') ~ '^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$'
       AND jsonb_typeof(c->'state') = 'string'
       AND (c->>'state') IN ('Ready', 'Progressing', 'Stalled', 'Unknown', 'Paused')
       AND jsonb_typeof(c->'reason') = 'string' AND (c->>'reason') ~ '^[A-Za-z]([A-Za-z0-9_,:]{0,126}[A-Za-z0-9_])?$'
       AND (SELECT bool_and(jsonb_typeof(c->k) = 'number' AND (c->>k) ~ '^[1-9][0-9]{0,18}$'
                            AND (c->>k)::numeric <= 9223372036854775807)
            FROM unnest(ARRAY['epoch', 'revision', 'generation']) k)
$_$;

-- Name: delivery_configuration_version(text, uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_configuration_version(p_tenant_id text, p_environment_uid uuid) RETURNS bigint
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    v BIGINT;
BEGIN
    IF p_tenant_id IS DISTINCT FROM current_setting('app.tenant_id', true) THEN
        RAISE EXCEPTION 'tenant % is not the tenant in scope', p_tenant_id USING ERRCODE = 'LD006';
    END IF;
    SELECT e.configuration_version INTO v FROM public.delivery_environments e
    WHERE e.environment_uid = p_environment_uid AND e.tenant_id = p_tenant_id AND e.deleted_at IS NULL;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not live in tenant %', p_environment_uid, p_tenant_id
            USING ERRCODE = 'LD001';
    END IF;
    RETURN v;
END
$$;

-- Name: delivery_confirm_retirement(text, uuid, uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_confirm_retirement(p_cell_id text, p_id uuid, p_claim_id uuid) RETURNS text
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    cmd  public.delivery_commands;
    env  public.delivery_environments;
    del  public.delivery_deletions;
    k    TEXT;
    ev   BIGINT;
    prev TEXT;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_confirm_retirement');
    -- Under READ COMMITTED only: each statement reads what the lock it waited for let commit,
    -- so the last of two cells confirming at once sees the other's confirmation.
    IF current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION 'delivery_confirm_retirement runs under READ COMMITTED, not %', current_setting('transaction_isolation')
            USING ERRCODE = 'LD006';
    END IF;
    IF num_nulls(p_cell_id, p_id, p_claim_id) > 0 THEN
        RAISE EXCEPTION 'delivery_confirm_retirement takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    -- The environment's row first, as every writer of the environment takes it.
    SELECT e.* INTO env FROM public.delivery_environments e
    JOIN public.delivery_commands c ON c.environment_uid = e.environment_uid
    WHERE c.id = p_id AND c.cell_id = p_cell_id
    FOR NO KEY UPDATE OF e;
    IF NOT FOUND THEN
        RETURN 'not_current';
    END IF;
    SELECT * INTO cmd FROM public.delivery_commands c
    WHERE c.id = p_id AND c.cell_id = p_cell_id
    FOR UPDATE;
    IF cmd.kind <> 'retire' THEN
        RETURN 'not_retire';
    END IF;
    IF COALESCE(cmd.claim_id = p_claim_id AND cmd.state = 'acknowledged', false) THEN
        RETURN 'replayed';
    END IF;
    cmd := public.delivery_current_claim(p_cell_id, p_id, p_claim_id);
    IF cmd.id IS NULL THEN
        RETURN 'not_current';
    END IF;

    SELECT * INTO del FROM public.delivery_deletions d WHERE d.environment_uid = cmd.environment_uid FOR UPDATE;
    -- The deletion supersedes every pending command and creates no other after its
    -- retirements, and no revision follows it (LD040). A pending retirement older than the
    -- cell's pending deletion, or one of a deletion that already ended, cannot exist: if it
    -- does, something else wrote the outbox, and nothing is confirmed.
    IF FOUND AND del.completed_at IS NOT NULL THEN
        RAISE EXCEPTION 'retirement % of cell % is pending after the deletion of environment % ended',
            p_id, p_cell_id, cmd.environment_uid USING ERRCODE = 'LD042';
    END IF;
    IF EXISTS (SELECT 1 FROM public.delivery_deletion_cells p
               WHERE p.environment_uid = cmd.environment_uid AND p.cell_id = cmd.cell_id AND p.confirmed_at IS NULL
                 AND (p.placement_epoch, p.revision) > (cmd.placement_epoch, cmd.revision)) THEN
        RAISE EXCEPTION 'retirement % of cell % is pending at a key older than the deletion of environment %',
            p_id, p_cell_id, cmd.environment_uid USING ERRCODE = 'LD041';
    END IF;

    UPDATE public.delivery_commands c
    SET state = 'acknowledged', completed_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE c.id = p_id;
    UPDATE public.delivery_deletion_cells p
    SET confirmed_at = clock_timestamp()
    WHERE p.environment_uid = cmd.environment_uid AND p.cell_id = cmd.cell_id AND p.confirmed_at IS NULL;
    -- The cell holds nothing of the environment any more: its state goes, so a status it
    -- sends later is stale and its version reads 0, as before its first acknowledgement.
    IF FOUND THEN
        DELETE FROM public.delivery_cell_states s
        WHERE s.environment_uid = cmd.environment_uid AND s.cell_id = cmd.cell_id;
    END IF;

    IF del.environment_uid IS NULL
       OR EXISTS (SELECT 1 FROM public.delivery_deletion_cells p
                  WHERE p.environment_uid = del.environment_uid AND p.confirmed_at IS NULL) THEN
        RETURN 'acknowledged';
    END IF;

    UPDATE public.delivery_environments e
    SET deleted_at = clock_timestamp(), active_revision = NULL
    WHERE e.environment_uid = env.environment_uid;
    k := 'delivery/' || del.environment_uid::text || '/' || del.operation_id::text || '/deleted';
    prev := current_setting('app.tenant_id', true);
    PERFORM set_config('app.tenant_id', del.tenant_id, true);
    INSERT INTO public.platform_events (idempotency_key, event_type, tenant_id, correlation_id, payload, source)
    VALUES (k, 'environment.deleted', del.tenant_id, del.operation_id::text,
        jsonb_build_object(
            'event', 'environment.deleted',
            'operation_id', del.operation_id,
            'project', env.project_id,
            'environment', env.environment,
            'environment_uid', env.environment_uid,
            'revision', del.revision,
            'occurred_at', to_char(clock_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')),
        'loop-runtime-api')
    RETURNING id INTO ev;
    PERFORM set_config('app.tenant_id', COALESCE(prev, ''), true);
    UPDATE public.delivery_deletions d SET completed_at = clock_timestamp(), terminal_event_id = ev
    WHERE d.environment_uid = del.environment_uid;
    RETURN 'acknowledged';
END
$$;

-- Name: delivery_commands; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.delivery_commands (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    tenant_id text NOT NULL,
    environment_uid uuid NOT NULL,
    cell_id text NOT NULL,
    placement_epoch bigint NOT NULL,
    revision bigint NOT NULL,
    revision_cell_id text NOT NULL,
    kind text NOT NULL,
    snapshot_digest text NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    claim_id uuid,
    claim_expires_at timestamp with time zone,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    last_error text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone,
    acked_resource_uid text,
    acked_generation bigint,
    acked_snapshot_digest text,
    CONSTRAINT delivery_commands_acked CHECK (
CASE kind
    WHEN 'apply'::text THEN ((state = 'acknowledged'::text) = ((acked_resource_uid IS NOT NULL) AND (acked_generation IS NOT NULL) AND (acked_snapshot_digest IS NOT NULL)))
    ELSE ((acked_resource_uid IS NULL) AND (acked_generation IS NULL) AND (acked_snapshot_digest IS NULL))
END),
    CONSTRAINT delivery_commands_acked_by_claim CHECK (((state <> 'acknowledged'::text) OR (claim_id IS NOT NULL))),
    CONSTRAINT delivery_commands_acked_snapshot_digest_check CHECK ((acked_snapshot_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT delivery_commands_apply_cell CHECK (((kind <> 'apply'::text) OR (cell_id = revision_cell_id))),
    CONSTRAINT delivery_commands_attempts_check CHECK ((attempts >= 0)),
    CONSTRAINT delivery_commands_claim_id_check CHECK ((claim_id <> '00000000-0000-0000-0000-000000000000'::uuid)),
    CONSTRAINT delivery_commands_claim_pair CHECK (((claim_id IS NULL) = (claim_expires_at IS NULL))),
    CONSTRAINT delivery_commands_completed CHECK (((state = 'pending'::text) = (completed_at IS NULL))),
    CONSTRAINT delivery_commands_id_check CHECK ((id <> '00000000-0000-0000-0000-000000000000'::uuid)),
    CONSTRAINT delivery_commands_kind_check CHECK ((kind = ANY (ARRAY['apply'::text, 'retire'::text]))),
    CONSTRAINT delivery_commands_placement_epoch_check CHECK ((placement_epoch >= 1)),
    CONSTRAINT delivery_commands_revision_check CHECK ((revision >= 1)),
    CONSTRAINT delivery_commands_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'acknowledged'::text, 'superseded'::text, 'failed'::text, 'blocked'::text])))
);

ALTER TABLE ONLY public.delivery_commands FORCE ROW LEVEL SECURITY;

-- Name: delivery_current_claim(text, uuid, uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_current_claim(p_cell_id text, p_id uuid, p_claim_id uuid) RETURNS public.delivery_commands
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    cmd public.delivery_commands;
BEGIN
    SELECT * INTO cmd FROM public.delivery_commands c
    WHERE c.id = p_id AND c.cell_id = p_cell_id
    FOR UPDATE;
    -- Fails closed: a NULL anywhere, a command with no claim or no expiry, is no claim.
    IF NOT COALESCE(FOUND AND cmd.state = 'pending' AND cmd.claim_id = p_claim_id
                    AND cmd.claim_expires_at IS NOT NULL, false) THEN
        RETURN NULL;
    END IF;
    IF cmd.claim_expires_at <= clock_timestamp() THEN
        UPDATE public.delivery_commands c
        SET claim_id = NULL, claim_expires_at = NULL, updated_at = clock_timestamp()
        WHERE c.id = p_id;
        RETURN NULL;
    END IF;
    RETURN cmd;
END
$$;

-- Name: delivery_decide(uuid, uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_decide(p_environment_uid uuid, p_request_id uuid) RETURNS TABLE(outcome text, operation_id uuid, revision bigint, reason text)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;
    q   public.delivery_certification_requests;
    rev public.delivery_revisions;
    st  public.delivery_cell_states;
    obs public.delivery_cell_observations;
    now_ TIMESTAMPTZ;
    required TEXT[];
    want TEXT;
    bad TEXT;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_decide');
    IF num_nulls(p_environment_uid, p_request_id) > 0 THEN
        RAISE EXCEPTION 'delivery_decide takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is unknown', p_environment_uid USING ERRCODE = 'LD001';
    END IF;
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no decision until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;
    SELECT * INTO q FROM public.delivery_certification_requests c
    WHERE c.request_id = p_request_id AND c.environment_uid = p_environment_uid
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'certification request % is unknown to environment %', p_request_id, p_environment_uid
            USING ERRCODE = 'LD034';
    END IF;
    IF env.inflight_operation_id IS NULL THEN
        RETURN QUERY SELECT 'stale'::text, q.operation_id, q.revision, 'no operation is in flight'::text;
        RETURN;
    END IF;
    IF env.inflight_operation_id <> q.operation_id THEN
        RETURN QUERY SELECT 'superseded'::text, q.operation_id, q.revision,
            format('operation %s is in flight', env.inflight_operation_id);
        RETURN;
    END IF;
    SELECT * INTO rev FROM public.delivery_revisions r
    WHERE r.environment_uid = q.environment_uid AND r.revision = q.revision;
    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = q.environment_uid AND s.cell_id = q.cell_id
    FOR UPDATE;
    -- The cell's row is held while the decision judges it: a message of the cell still
    -- uncommitted is waited for, not read around (#1518), and the cell's clock is the
    -- highest instant its row recorded, so a clock that steps back does not shorten a
    -- silence (#1517).
    SELECT * INTO obs FROM public.delivery_cell_observations o WHERE o.cell_id = q.cell_id FOR UPDATE;
    IF FOUND THEN
        now_ := GREATEST(clock_timestamp(), obs.clock_high_water);
        UPDATE public.delivery_cell_observations o SET clock_high_water = now_ WHERE o.cell_id = obs.cell_id;
    END IF;
    IF obs.cell_id IS NULL OR obs.seen_at < now_ - obs.observation_timeout THEN
        RETURN QUERY SELECT 'observation_unavailable'::text, q.operation_id, q.revision,
            format('cell %s is not observed', q.cell_id);
        RETURN;
    END IF;
    IF q.observation_session <> obs.observation_session THEN
        RETURN QUERY SELECT 'superseded'::text, q.operation_id, q.revision,
            format('the request is of observation session %s, the cell is in %s', q.observation_session, obs.observation_session);
        RETURN;
    END IF;
    IF now_ > q.valid_until THEN
        RETURN QUERY SELECT 'expired'::text, q.operation_id, q.revision,
            format('the request was valid until %s', q.valid_until);
        RETURN;
    END IF;
    IF st.status_uid IS NULL THEN
        RETURN QUERY SELECT 'not_ready'::text, q.operation_id, q.revision, 'no status of the revision'::text;
        RETURN;
    END IF;
    IF st.status_session IS DISTINCT FROM obs.observation_session THEN
        RETURN QUERY SELECT 'superseded'::text, q.operation_id, q.revision,
            'the latest status is not of the current observation session'::text;
        RETURN;
    END IF;
    -- The environment's latest word in the session is a status of the operation: an
    -- unavailable report after it, or a status counted for another operation or session,
    -- leaves the environment unobserved until a status of the operation counts again
    -- (the progress deadline's decidable predicate).
    IF st.progress_counted_at IS NULL OR st.progress_counted_session IS DISTINCT FROM obs.observation_session
       OR st.progress_operation_id IS DISTINCT FROM q.operation_id THEN
        RETURN QUERY SELECT 'observation_unavailable'::text, q.operation_id, q.revision,
            format('environment %s has no status of the operation counted in the session since its last report', q.environment_uid);
        RETURN;
    END IF;
    IF st.status_base_version < q.status_version THEN
        RETURN QUERY SELECT 'not_ready'::text, q.operation_id, q.revision,
            'the latest status was accepted before the request'::text;
        RETURN;
    END IF;
    IF st.status_uid <> st.acked_resource_uid THEN
        RETURN QUERY SELECT 'not_ready'::text, q.operation_id, q.revision,
            format('the latest status is of release %s, the acknowledgement read back %s', st.status_uid, st.acked_resource_uid);
        RETURN;
    END IF;
    required := public.delivery_required_components(rev.snapshot);
    -- A paused revision's components are positive Paused, every other revision's Ready
    -- (migration delivery_paused_revision): a component of a paused revision reported Ready
    -- still runs, and one of a running revision reported Paused does not serve.
    want := CASE WHEN public.delivery_snapshot_paused(rev.snapshot) THEN 'Paused' ELSE 'Ready' END;
    -- A component of the revision reported for its intent and not Ready is a negative
    -- observation: it holds the activation back whatever else is missing.
    SELECT format('component %s is %s: %s', c->>'name', c->>'state', c->>'reason') INTO bad
    FROM jsonb_array_elements(st.status_components) e(c)
    WHERE c->>'name' = ANY (required) AND c->>'state' <> want
      AND (c->>'epoch')::bigint = rev.placement_epoch AND (c->>'revision')::bigint = rev.revision
      AND (c->>'generation')::bigint = st.status_generation
    ORDER BY c->>'name' LIMIT 1;
    IF bad IS NOT NULL THEN
        RETURN QUERY SELECT 'negative'::text, q.operation_id, q.revision, bad;
        RETURN;
    END IF;
    SELECT format('component %s is not reported for the revision', n) INTO bad
    FROM unnest(required) n
    WHERE NOT EXISTS (SELECT 1 FROM jsonb_array_elements(st.status_components) e(c)
                      WHERE c->>'name' = n
                        AND (c->>'epoch')::bigint = rev.placement_epoch AND (c->>'revision')::bigint = rev.revision
                        AND (c->>'generation')::bigint = st.status_generation)
    ORDER BY n LIMIT 1;
    IF bad IS NULL THEN
        SELECT format('component %s is not one of the revision', c->>'name') INTO bad
        FROM jsonb_array_elements(st.status_components) e(c)
        WHERE NOT (c->>'name' = ANY (required))
        ORDER BY c->>'name' LIMIT 1;
    END IF;
    -- An empty revision is the removal of the environment's last app, and only that.
    IF bad IS NULL AND cardinality(required) = 0 AND env.inflight_operation_kind IS DISTINCT FROM 'remove_app' THEN
        bad := 'the revision has no component';
    END IF;
    IF bad IS NULL AND NOT (st.status_ready AND st.status_observed_generation = st.status_generation) THEN
        bad := 'the release is not Ready at its generation';
    END IF;
    IF bad IS NOT NULL THEN
        RETURN QUERY SELECT 'not_ready'::text, q.operation_id, q.revision, bad;
        RETURN;
    END IF;
    UPDATE public.delivery_certification_requests c SET closed_at = now_ WHERE c.request_id = q.request_id;
    PERFORM public.delivery_finish_operation(env.tenant_id, env.environment_uid, q.operation_id, q.revision,
        'succeeded', '', '');
    RETURN QUERY SELECT 'activated'::text, q.operation_id, q.revision, ''::text;
END
$$;

-- Name: delivery_defer_command(text, uuid, uuid, double precision, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_defer_command(p_cell_id text, p_id uuid, p_claim_id uuid, p_retry_seconds double precision, p_last_error text) RETURNS boolean
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    cmd public.delivery_commands;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_defer_command');
    IF num_nulls(p_cell_id, p_id, p_claim_id, p_retry_seconds, p_last_error) > 0 THEN
        RAISE EXCEPTION 'delivery_defer_command takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_retry_seconds < 0 THEN
        RAISE EXCEPTION 'a negative retry delay: % s', p_retry_seconds USING ERRCODE = 'LD006';
    END IF;
    cmd := public.delivery_current_claim(p_cell_id, p_id, p_claim_id);
    IF cmd.id IS NULL THEN
        RETURN false;
    END IF;
    UPDATE public.delivery_commands c
    SET claim_id = NULL, claim_expires_at = NULL,
        next_attempt_at = clock_timestamp() + make_interval(secs => p_retry_seconds),
        last_error = p_last_error, updated_at = clock_timestamp()
    WHERE c.id = p_id;
    RETURN true;
END
$$;

-- Name: delivery_deletion_blocks_workflow_runs(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_deletion_blocks_workflow_runs() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
BEGIN
    IF NEW.operation_id IS NOT NULL
       AND EXISTS (SELECT 1 FROM public.delivery_deletions d WHERE d.environment_uid = NEW.environment_uid) THEN
        RAISE EXCEPTION 'delivery environment % is being deleted: no workflow run after its deletion', NEW.environment_uid
            USING ERRCODE = 'LD040';
    END IF;
    RETURN NEW;
END
$$;

-- Name: delivery_desired_changes(uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_desired_changes(p_environment_uid uuid) RETURNS jsonb
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT COALESCE(jsonb_object_agg(d.operation_kind, d.operation_id), '{}')
    FROM (SELECT DISTINCT ON (o.operation_kind) o.operation_kind, o.operation_id
          FROM public.delivery_operations o
          WHERE o.environment_uid = p_environment_uid AND o.configuration_seq IS NOT NULL
            AND o.state NOT IN ('superseded', 'cancelled')
          ORDER BY o.operation_kind, o.configuration_seq DESC) d
$$;

-- Name: delivery_end_release(text, uuid, uuid, text, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_end_release(p_tenant_id text, p_environment_uid uuid, p_operation_id uuid, p_release_id text, p_transition text) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    env        public.delivery_environments;
    rel_status TEXT;
    rel        public.releases;
BEGIN
    -- The releases this end may change, its own and the environment's ACTIVE one, are locked
    -- in id order before any is read. The project-delete cascade locks all of the
    -- environment's releases in that order (LockReleaseStatusesByEnv), so the two cannot
    -- deadlock, and neither acts on a status the other is changing: this path does not take
    -- the environment lock. No other release is locked: a rollback and the GitOps activation
    -- lock theirs in an order of their own, and an end that held one of them could close a
    -- cycle.
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid;
    PERFORM 1 FROM public.releases r
    WHERE r.tenant_id = p_tenant_id AND r.project_id = env.project_id AND r.environment = env.environment
      AND (r.id = p_release_id OR r.status = 'ACTIVE')
    ORDER BY r.id
    FOR UPDATE;
    rel_status := public.delivery_release_of(p_tenant_id, p_environment_uid, p_operation_id, p_release_id);
    IF rel_status NOT IN ('READY', 'PENDING') THEN
        RETURN;
    END IF;
    SELECT * INTO rel FROM public.releases r WHERE r.id = p_release_id AND r.tenant_id = p_tenant_id;
    IF rel_status = 'READY' THEN
        PERFORM public.delivery_step_release(rel.id, rel.tenant_id, 'READY', 'PENDING');
    END IF;
    IF p_transition = 'succeeded' THEN
        UPDATE public.releases r SET status = 'SUPERSEDED'
        WHERE r.tenant_id = rel.tenant_id AND r.project_id = rel.project_id
          AND r.environment = rel.environment AND r.status = 'ACTIVE' AND r.id <> rel.id;
        PERFORM public.delivery_step_release(rel.id, rel.tenant_id, 'PENDING', 'ACTIVE');
    ELSIF p_transition = 'failed' THEN
        PERFORM public.delivery_step_release(rel.id, rel.tenant_id, 'PENDING', 'SYNC_FAILED');
    ELSE
        PERFORM public.delivery_step_release(rel.id, rel.tenant_id, 'PENDING', 'CANCELLED');
    END IF;
END
$$;

-- Name: delivery_end_removal(text, uuid, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_end_removal(p_tenant_id text, p_environment_uid uuid, p_release_id text) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    env public.delivery_environments;
BEGIN
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid;
    PERFORM 1 FROM public.releases r
    WHERE r.tenant_id = p_tenant_id AND r.project_id = env.project_id AND r.environment = env.environment
      AND (r.id = p_release_id OR r.status = 'ACTIVE')
    ORDER BY r.id
    FOR UPDATE;
    UPDATE public.releases r SET status = 'SUPERSEDED'
    WHERE r.id = p_release_id AND r.tenant_id = p_tenant_id AND r.status = 'ACTIVE';
    UPDATE public.environment_targets t SET active_release_id = NULL, updated_at = now()
    WHERE t.tenant_id = p_tenant_id AND t.project_id = env.project_id AND t.environment = env.environment
      AND t.active_release_id = p_release_id;
END
$$;

-- Name: delivery_end_rollback(text, uuid, uuid, text, text, text, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_end_rollback(p_tenant_id text, p_environment_uid uuid, p_operation_id uuid, p_release_id text, p_transition text, p_reason_code text, p_reason text) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    env        public.delivery_environments;
    rel_status TEXT;
    failure    TEXT;
BEGIN
    -- The releases this end may change, the target and the environment's ACTIVE one, are
    -- locked in id order before any is read, as delivery_end_release locks a deploy's.
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid;
    PERFORM 1 FROM public.releases r
    WHERE r.tenant_id = p_tenant_id AND r.project_id = env.project_id AND r.environment = env.environment
      AND (r.id = p_release_id OR r.status = 'ACTIVE')
    ORDER BY r.id
    FOR UPDATE;
    rel_status := public.delivery_release_of(p_tenant_id, p_environment_uid, p_operation_id, p_release_id);
    IF p_transition = 'succeeded' AND rel_status = 'SUPERSEDED' THEN
        UPDATE public.releases r SET status = 'SUPERSEDED'
        WHERE r.tenant_id = p_tenant_id AND r.project_id = env.project_id
          AND r.environment = env.environment AND r.status = 'ACTIVE' AND r.id <> p_release_id;
        PERFORM public.delivery_step_release(p_release_id, p_tenant_id, 'SUPERSEDED', 'ACTIVE');
        rel_status := 'ACTIVE';
    END IF;
    IF p_transition = 'succeeded' AND rel_status = 'ACTIVE' THEN
        failure := '';
    ELSIF p_transition = 'succeeded' THEN
        failure := format('the target release %s is %s and was not made active', p_release_id, rel_status);
    ELSE
        failure := COALESCE(NULLIF(p_reason, ''), NULLIF(p_reason_code, ''), 'the rollback ended ' || p_transition);
    END IF;
    UPDATE public.rollbacks b
    SET status = CASE WHEN failure = '' THEN 'SUCCEEDED' ELSE 'FAILED' END,
        failure_reason = failure, finished_at = clock_timestamp()
    WHERE b.tenant_id = p_tenant_id AND b.operation_id = p_operation_id AND b.status = 'IN_PROGRESS';
END
$$;

-- Name: delivery_environments_active_guard(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_environments_active_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.active_revision IS NOT NULL
       AND (NEW.active_revision IS NULL OR NEW.active_revision < OLD.active_revision)
       AND NOT (NEW.active_revision IS NULL AND NEW.deleted_at IS NOT NULL) THEN
        RAISE EXCEPTION 'delivery environment % active revision only grows (% to %)',
            OLD.environment_uid, OLD.active_revision, NEW.active_revision USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;

-- Name: delivery_environments_guard(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_environments_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.last_revision < OLD.last_revision THEN
        RAISE EXCEPTION 'delivery environment % revision counter only grows (% to %)',
            OLD.environment_uid, OLD.last_revision, NEW.last_revision USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.placement_epoch < OLD.placement_epoch THEN
        RAISE EXCEPTION 'delivery environment % placement epoch only grows (% to %)',
            OLD.environment_uid, OLD.placement_epoch, NEW.placement_epoch USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;

-- Name: delivery_fail_command(text, uuid, uuid, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_fail_command(p_cell_id text, p_id uuid, p_claim_id uuid, p_last_error text) RETURNS boolean
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    cmd public.delivery_commands;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_fail_command');
    IF num_nulls(p_cell_id, p_id, p_claim_id, p_last_error) > 0 THEN
        RAISE EXCEPTION 'delivery_fail_command takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    cmd := public.delivery_current_claim(p_cell_id, p_id, p_claim_id);
    IF cmd.id IS NULL THEN
        RETURN false;
    END IF;
    UPDATE public.delivery_commands c
    SET state = 'failed', last_error = p_last_error, completed_at = clock_timestamp(),
        updated_at = clock_timestamp()
    WHERE c.id = p_id;
    RETURN true;
END
$$;

-- Name: delivery_fail_on_progress_deadline(uuid, uuid, double precision); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_fail_on_progress_deadline(p_environment_uid uuid, p_operation_id uuid, p_progress_budget_seconds double precision) RETURNS TABLE(outcome text, operation_id uuid, revision bigint, reason text)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
#variable_conflict use_column
DECLARE
    env  public.delivery_environments;
    op   public.delivery_operations;
    rev  public.delivery_revisions;
    st   public.delivery_cell_states;
    obs  public.delivery_cell_observations;
    now_ TIMESTAMPTZ;
    budget INTERVAL;
    required TEXT[];
    want TEXT;
    bad  TEXT;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_fail_on_progress_deadline');
    IF num_nulls(p_environment_uid, p_operation_id, p_progress_budget_seconds) > 0 THEN
        RAISE EXCEPTION 'delivery_fail_on_progress_deadline takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF NOT (p_progress_budget_seconds > 0 AND p_progress_budget_seconds <= 86400) THEN
        RAISE EXCEPTION 'delivery_fail_on_progress_deadline: a budget of % s is not above 0 and at most 86400', p_progress_budget_seconds
            USING ERRCODE = 'LD006';
    END IF;
    budget := make_interval(secs => p_progress_budget_seconds);
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is unknown', p_environment_uid USING ERRCODE = 'LD001';
    END IF;
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no decision until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'operation % is unknown to environment %', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD030';
    END IF;
    -- A pending operation has no deadline running: it has not started.
    IF op.state = 'pending' THEN
        RETURN QUERY SELECT 'superseded'::text, op.operation_id, NULL::bigint,
            format('the operation waits behind %s', COALESCE(env.inflight_operation_id::text, 'no operation'));
        RETURN;
    END IF;
    IF env.inflight_operation_id IS DISTINCT FROM op.operation_id THEN
        RETURN QUERY SELECT 'stale'::text, op.operation_id, op.revision, format('the operation ended as %s', op.state);
        RETURN;
    END IF;
    SELECT * INTO rev FROM public.delivery_revisions r
    WHERE r.environment_uid = op.environment_uid AND r.revision = op.revision;
    -- The environment's cell, the one the progress deadline is counted in (000105).
    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = env.environment_uid AND s.cell_id = env.cell_id
    FOR UPDATE;
    -- The cell's row is held while the deadline is judged, as delivery_decide holds it: a
    -- report still uncommitted is waited for, and the cell's clock never goes back (#1517,
    -- #1518).
    SELECT * INTO obs FROM public.delivery_cell_observations o WHERE o.cell_id = env.cell_id FOR UPDATE;
    IF FOUND THEN
        now_ := GREATEST(clock_timestamp(), obs.clock_high_water);
        UPDATE public.delivery_cell_observations o SET clock_high_water = now_ WHERE o.cell_id = obs.cell_id;
    END IF;
    IF obs.cell_id IS NULL OR obs.seen_at < now_ - obs.observation_timeout THEN
        RETURN QUERY SELECT 'observation_unavailable'::text, op.operation_id, op.revision,
            format('cell %s is not observed', env.cell_id);
        RETURN;
    END IF;
    -- The progress deadline's decidable predicate (000105, DeliveryProgressDeadline): the
    -- environment's latest word in the session is a status of this operation.
    IF st.environment_uid IS NULL OR st.progress_counted_at IS NULL
       OR st.progress_counted_session IS DISTINCT FROM obs.observation_session
       OR st.progress_operation_id IS DISTINCT FROM op.operation_id THEN
        RETURN QUERY SELECT 'observation_unavailable'::text, op.operation_id, op.revision,
            format('environment %s has no status of the operation counted in the session since its last report', op.environment_uid);
        RETURN;
    END IF;
    -- The status judged is of the current session too, as delivery_decide reads it: a
    -- status of a replaced session never fails the operation; it leaves the environment
    -- unobserved until the current session reports again.
    IF st.status_session IS DISTINCT FROM obs.observation_session THEN
        RETURN QUERY SELECT 'observation_unavailable'::text, op.operation_id, op.revision,
            'the latest status is not of the current observation session'::text;
        RETURN;
    END IF;
    IF st.progress_consumed < budget THEN
        RETURN QUERY SELECT 'within_deadline'::text, op.operation_id, op.revision,
            format('%s of the %s budget counted', st.progress_consumed, budget);
        RETURN;
    END IF;
    -- The diagnosis the CLI shows: the first component of the revision the cell reported not
    -- Ready for it, as delivery_decide reads a negative observation.
    required := public.delivery_required_components(rev.snapshot);
    -- A paused revision's components are positive Paused, every other revision's Ready
    -- (migration delivery_paused_revision): a component of a paused revision reported Ready
    -- still runs, and one of a running revision reported Paused does not serve.
    want := CASE WHEN public.delivery_snapshot_paused(rev.snapshot) THEN 'Paused' ELSE 'Ready' END;
    SELECT format('component %s is %s: %s', c->>'name', c->>'state', c->>'reason') INTO bad
    FROM jsonb_array_elements(st.status_components) e(c)
    WHERE c->>'name' = ANY (required) AND c->>'state' <> want
      AND (c->>'epoch')::bigint = rev.placement_epoch AND (c->>'revision')::bigint = rev.revision
      AND (c->>'generation')::bigint = st.status_generation
    ORDER BY c->>'name' LIMIT 1;
    -- A revision the latest status shows Ready is the activation's to decide: its time ran
    -- on while the activator asked for a certification, not while the components failed to
    -- come up. Every required component reported Ready for the revision at the status's
    -- generation, no component outside the revision, the release Ready at that generation,
    -- and the status of the release the acknowledgement read back: what delivery_decide
    -- certifies, but for the request.
    IF bad IS NULL AND cardinality(required) > 0
       AND st.status_uid IS NOT DISTINCT FROM st.acked_resource_uid
       AND st.status_ready AND st.status_observed_generation = st.status_generation
       AND NOT EXISTS (SELECT 1 FROM unnest(required) n
                       WHERE NOT EXISTS (SELECT 1 FROM jsonb_array_elements(st.status_components) e(c)
                                         WHERE c->>'name' = n AND c->>'state' = want
                                           AND (c->>'epoch')::bigint = rev.placement_epoch
                                           AND (c->>'revision')::bigint = rev.revision
                                           AND (c->>'generation')::bigint = st.status_generation))
       AND NOT EXISTS (SELECT 1 FROM jsonb_array_elements(st.status_components) e(c)
                       WHERE NOT (c->>'name' = ANY (required))) THEN
        RETURN QUERY SELECT 'ready'::text, op.operation_id, op.revision,
            'the latest status shows every component of the revision Ready: the activation decides'::text;
        RETURN;
    END IF;
    bad := format('the progress deadline of %s ran out', budget) || COALESCE('; ' || bad, '');
    PERFORM public.delivery_finish_operation(env.tenant_id, env.environment_uid, op.operation_id, op.revision,
        'failed', 'PROGRESS_DEADLINE_EXCEEDED', left(bad, 1024));
    RETURN QUERY SELECT 'failed'::text, op.operation_id, op.revision, left(bad, 1024);
END
$$;

-- Name: delivery_fail_render(uuid, uuid, jsonb, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_fail_render(p_environment_uid uuid, p_operation_id uuid, p_changes jsonb, p_reason text) RETURNS TABLE(outcome text, event_id bigint)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;
    op  public.delivery_operations;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_fail_render');
    IF num_nulls(p_environment_uid, p_operation_id, p_changes, p_reason) > 0 THEN
        RAISE EXCEPTION 'delivery_fail_render takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is unknown', p_environment_uid USING ERRCODE = 'LD001';
    END IF;
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id;
    IF NOT FOUND OR op.state <> 'starting' OR env.inflight_operation_id IS DISTINCT FROM op.operation_id THEN
        RETURN QUERY SELECT 'not_starting'::text, NULL::bigint;
        RETURN;
    END IF;
    IF public.delivery_render_changes(p_environment_uid, p_operation_id) IS DISTINCT FROM p_changes THEN
        RETURN QUERY SELECT 'changed'::text, NULL::bigint;
        RETURN;
    END IF;
    RETURN QUERY SELECT f.outcome, f.event_id
    FROM public.delivery_finish_operation(env.tenant_id, p_environment_uid, p_operation_id, NULL, 'failed',
        'MANIFEST_RENDER_FAILED', p_reason, NULL) AS f;
END
$$;

-- Name: delivery_finish_operation(text, uuid, uuid, bigint, text, text, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_finish_operation(p_tenant_id text, p_environment_uid uuid, p_operation_id uuid, p_expected_revision bigint, p_transition text, p_reason_code text, p_reason text) RETURNS TABLE(outcome text, event_id bigint)
    LANGUAGE sql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT f.outcome, f.event_id
    FROM public.delivery_finish_operation(p_tenant_id, p_environment_uid, p_operation_id, p_expected_revision,
        p_transition, p_reason_code, p_reason, NULL) AS f
$$;

-- Name: delivery_finish_operation(text, uuid, uuid, bigint, text, text, text, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_finish_operation(p_tenant_id text, p_environment_uid uuid, p_operation_id uuid, p_expected_revision bigint, p_transition text, p_reason_code text, p_reason text, p_failed_kind text) RETURNS TABLE(outcome text, event_id bigint)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
#variable_conflict use_column
DECLARE
    env      public.delivery_environments;
    op       public.delivery_operations;
    rev      public.delivery_revisions;
    pend     public.delivery_operations;
    m        public.delivery_operations;
    x        UUID;
    h        UUID;
    ev       BIGINT;
    by_apply BOOLEAN;
BEGIN
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id, p_transition, p_reason_code, p_reason) > 0 THEN
        RAISE EXCEPTION 'delivery_finish_operation takes no NULL argument but the revision of a starting operation and the failed kind'
            USING ERRCODE = 'LD006';
    END IF;
    IF p_transition NOT IN ('succeeded', 'failed', 'cancelled')
       OR NOT public.delivery_reason_code_fits(p_transition, p_reason_code)
       OR (p_transition = 'succeeded' AND p_reason <> '')
       OR octet_length(p_reason) > 1024
       OR (p_failed_kind IS NOT NULL AND (p_transition <> 'failed' OR NOT public.delivery_is_configuration_kind(p_failed_kind))) THEN
        RAISE EXCEPTION 'delivery_finish_operation: transition % does not take reason code % or failed kind %, a success takes no reason, and a reason is at most 1024 bytes',
            p_transition, p_reason_code, p_failed_kind USING ERRCODE = 'LD006';
    END IF;

    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not in tenant %', p_environment_uid, p_tenant_id
            USING ERRCODE = 'LD001';
    END IF;
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no operation ends until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'operation % is unknown to environment %', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD030';
    END IF;
    IF op.revision IS DISTINCT FROM p_expected_revision THEN
        RAISE EXCEPTION 'operation % of environment % recorded revision %, not %', p_operation_id,
            p_environment_uid, op.revision, p_expected_revision USING ERRCODE = 'LD031';
    END IF;
    IF op.state NOT IN ('pending', 'starting', 'in_flight') THEN
        IF op.state = p_transition AND op.reason_code = p_reason_code THEN
            RETURN QUERY SELECT 'replayed'::text, op.terminal_event_id;
            RETURN;
        END IF;
        RAISE EXCEPTION 'operation % of environment % ended as % (%), not % (%)', p_operation_id,
            p_environment_uid, op.state, op.reason_code, p_transition, p_reason_code USING ERRCODE = 'LD031';
    END IF;
    IF env.inflight_operation_id IS DISTINCT FROM op.operation_id THEN
        RAISE EXCEPTION 'operation % is not in flight in environment %', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD004';
    END IF;
    -- An operation fails on the apply of a change it carries, and of no other: one folded
    -- into it, or one its render carried (a change wanted since an earlier revision).
    IF p_failed_kind IS NOT NULL AND NOT COALESCE(op.rendered_configuration ? p_failed_kind, false) AND NOT EXISTS (
        SELECT 1 FROM public.delivery_operations o
        WHERE o.environment_uid = p_environment_uid AND o.operation_kind = p_failed_kind
          AND (o.operation_id = op.operation_id OR (o.folded_into_operation_id = op.operation_id AND o.state = 'pending'))) THEN
        RAISE EXCEPTION 'operation % of environment % carries no % change to fail on', p_operation_id, p_environment_uid,
            p_failed_kind USING ERRCODE = 'LD006';
    END IF;
    IF op.state = 'starting' AND p_transition = 'succeeded' THEN
        RAISE EXCEPTION 'operation % of environment % has no revision yet to succeed with', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD031';
    END IF;

    IF p_transition = 'succeeded' THEN
        SELECT * INTO rev FROM public.delivery_revisions r
        WHERE r.environment_uid = op.environment_uid AND r.revision = op.revision;
        IF NOT EXISTS (SELECT 1 FROM public.delivery_cell_states c
                       WHERE c.environment_uid = rev.environment_uid AND c.cell_id = rev.cell_id
                         AND c.acked_epoch = rev.placement_epoch AND c.acked_revision = rev.revision) THEN
            RAISE EXCEPTION 'revision % of environment % is not acknowledged by cell %', rev.revision,
                p_environment_uid, rev.cell_id USING ERRCODE = 'LD032';
        END IF;
        UPDATE public.delivery_environments e SET active_revision = op.revision
        WHERE e.environment_uid = env.environment_uid;
    END IF;

    -- The pending set's carrier and the members of this set, before anything is ended.
    SELECT * INTO pend FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.state = 'pending' AND o.folded_into_operation_id IS NULL
    FOR UPDATE;
    PERFORM 1 FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
      AND o.folded_into_operation_id IN (op.operation_id, pend.operation_id)
    ORDER BY o.operation_id
    FOR UPDATE;

    by_apply := public.delivery_is_configuration_kind(op.operation_kind) OR p_failed_kind IS NOT NULL;
    ev := public.delivery_record_operation_end(p_tenant_id, p_environment_uid, p_operation_id,
        p_transition, p_reason_code, p_reason, NULL, p_failed_kind);

    FOR m IN SELECT * FROM public.delivery_operations o
             WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
               AND o.folded_into_operation_id = op.operation_id
             ORDER BY o.configuration_seq
    LOOP
        IF p_transition = 'succeeded' THEN
            PERFORM public.delivery_record_operation_end(p_tenant_id, p_environment_uid, m.operation_id,
                'succeeded', '', '', NULL, NULL);
        ELSIF by_apply THEN
            PERFORM public.delivery_record_operation_end(p_tenant_id, p_environment_uid, m.operation_id,
                p_transition, p_reason_code, p_reason, NULL, p_failed_kind);
        ELSIF pend.operation_id IS NOT NULL THEN
            -- Handed on to the pending set: a change of the same kind there is newer.
            SELECT o.operation_id INTO x FROM public.delivery_operations o
            WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
              AND o.operation_kind = m.operation_kind
              AND (o.operation_id = pend.operation_id OR o.folded_into_operation_id = pend.operation_id);
            IF FOUND THEN
                PERFORM public.delivery_record_operation_end(p_tenant_id, p_environment_uid, m.operation_id,
                    'superseded', 'SUPERSEDED', '', x, NULL);
            ELSE
                UPDATE public.delivery_operations o SET folded_into_operation_id = pend.operation_id
                WHERE o.environment_uid = m.environment_uid AND o.operation_id = m.operation_id;
            END IF;
        ELSE
            -- With none pending, the changes start as a set of their own: the newest carries it.
            h := m.operation_id;
        END IF;
    END LOOP;
    IF h IS NOT NULL THEN
        UPDATE public.delivery_operations o
        SET folded_into_operation_id = CASE WHEN o.operation_id = h THEN NULL ELSE h END
        WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
          AND o.folded_into_operation_id = op.operation_id;
    END IF;

    -- The environment admits its next operation: the pending set, or the changes handed on.
    IF pend.operation_id IS NOT NULL THEN
        PERFORM public.delivery_start_pending_operation(env.environment_uid);
    ELSIF h IS NOT NULL THEN
        IF current_setting('transaction_isolation') <> 'read committed' THEN
            RAISE EXCEPTION 'a terminal transition runs under READ COMMITTED, not %', current_setting('transaction_isolation')
                USING ERRCODE = 'LD035';
        END IF;
        PERFORM public.delivery_start_operation(env.environment_uid, h);
    ELSIF public.delivery_start_pending_operation(env.environment_uid) IS NULL THEN
        UPDATE public.delivery_environments e SET inflight_operation_id = NULL, inflight_operation_kind = NULL
        WHERE e.environment_uid = env.environment_uid;
    END IF;
    RETURN QUERY SELECT 'finished'::text, ev;
END
$$;

-- Name: delivery_is_configuration_kind(text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_is_configuration_kind(p_operation_kind text) RETURNS boolean
    LANGUAGE sql IMMUTABLE STRICT
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT p_operation_kind IN ('scale', 'pause', 'resume', 'domain')
$$;

-- Name: delivery_observe_cell(text, uuid, bigint, double precision); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_observe_cell(p_cell_id text, p_session_id uuid, p_report_seq bigint, p_observation_timeout_seconds double precision) RETURNS text
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    obs public.delivery_cell_observations;
    now_ TIMESTAMPTZ;
    silent BOOLEAN;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_observe_cell');
    IF num_nulls(p_cell_id, p_session_id, p_report_seq, p_observation_timeout_seconds) > 0 THEN
        RAISE EXCEPTION 'delivery_observe_cell takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_report_seq < 1 OR p_observation_timeout_seconds <= 0 OR p_observation_timeout_seconds > 86400 THEN
        RAISE EXCEPTION 'delivery_observe_cell: report % must be at least 1 and the timeout % s above 0 and at most a day',
            p_report_seq, p_observation_timeout_seconds USING ERRCODE = 'LD006';
    END IF;
    -- The cell's first report. Of two first reports at once one inserts, and the other
    -- waits for it and goes on below with the row it wrote. One instant for every column,
    -- so the row holds clock_high_water >= seen_at >= reported_at.
    now_ := clock_timestamp();
    INSERT INTO public.delivery_cell_observations AS o (cell_id, session_id, observation_session,
        report_seq, session_first_seq, reported_at, seen_at, clock_high_water, observation_timeout, updated_at)
    VALUES (p_cell_id, p_session_id, 1, p_report_seq, p_report_seq, now_, now_, now_,
        make_interval(secs => p_observation_timeout_seconds), now_)
    ON CONFLICT (cell_id) DO NOTHING
    RETURNING * INTO obs;
    IF FOUND THEN
        INSERT INTO public.delivery_cell_observation_sessions (cell_id, session_id, observation_session, opened_at)
        VALUES (p_cell_id, p_session_id, 1, obs.reported_at);
        RETURN 'opened';
    END IF;
    SELECT * INTO obs FROM public.delivery_cell_observations o WHERE o.cell_id = p_cell_id FOR UPDATE;
    -- The cell's clock never goes back: a clock behind the highest instant the cell's row
    -- recorded reads that instant, so a silence a decision saw stays seen.
    now_ := GREATEST(clock_timestamp(), obs.clock_high_water);
    silent := obs.seen_at < now_ - obs.observation_timeout;
    UPDATE public.delivery_cell_observations o SET clock_high_water = now_ WHERE o.cell_id = p_cell_id;
    IF obs.session_id = p_session_id THEN
        IF p_report_seq < obs.report_seq THEN
            RETURN 'stale';
        ELSIF p_report_seq = obs.report_seq THEN
            RETURN 'unchanged';
        END IF;
        UPDATE public.delivery_cell_observations o
        SET observation_session = CASE WHEN silent THEN o.observation_session + 1 ELSE o.observation_session END,
            observation_timeout = CASE WHEN silent THEN make_interval(secs => p_observation_timeout_seconds)
                ELSE o.observation_timeout END,
            session_first_seq = CASE WHEN silent THEN p_report_seq ELSE o.session_first_seq END,
            report_seq = p_report_seq, reported_at = now_, seen_at = now_,
            updated_at = clock_timestamp()
        WHERE o.cell_id = p_cell_id;
        IF silent THEN
            RETURN 'opened';
        END IF;
        RETURN 'taken';
    END IF;
    IF EXISTS (SELECT 1 FROM public.delivery_cell_observation_sessions s
               WHERE s.cell_id = p_cell_id AND s.session_id = p_session_id) THEN
        RETURN 'stale';
    END IF;
    UPDATE public.delivery_cell_observations o
    SET session_id = p_session_id, observation_session = o.observation_session + 1,
        session_first_seq = p_report_seq,
        observation_timeout = make_interval(secs => p_observation_timeout_seconds),
        report_seq = p_report_seq, reported_at = now_, seen_at = now_,
        updated_at = clock_timestamp()
    WHERE o.cell_id = p_cell_id;
    INSERT INTO public.delivery_cell_observation_sessions (cell_id, session_id, observation_session, opened_at)
    VALUES (p_cell_id, p_session_id, obs.observation_session + 1, now_);
    RETURN 'opened';
END
$$;

-- Name: delivery_operations_after_deletion(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_operations_after_deletion() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.delivery_deletions d WHERE d.environment_uid = NEW.environment_uid) THEN
        RAISE EXCEPTION 'delivery environment % is being deleted: no operation after its deletion', NEW.environment_uid
            USING ERRCODE = 'LD040';
    END IF;
    RETURN NEW;
END
$$;

-- Name: delivery_operations_guard(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_operations_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.state NOT IN ('pending', 'starting', 'in_flight') THEN
        RAISE EXCEPTION 'delivery operation % ended as % and never changes again', OLD.operation_id, OLD.state
            USING ERRCODE = 'check_violation';
    END IF;
    IF (NEW.environment_uid, NEW.operation_id, NEW.tenant_id, NEW.operation_kind, NEW.release_id,
        NEW.source_environment_uid, NEW.correlation_id, NEW.created_at, NEW.request_digest,
        NEW.configuration, NEW.configuration_seq, NEW.snapshot_configuration_version)
       IS DISTINCT FROM
       (OLD.environment_uid, OLD.operation_id, OLD.tenant_id, OLD.operation_kind, OLD.release_id,
        OLD.source_environment_uid, OLD.correlation_id, OLD.created_at, OLD.request_digest,
        OLD.configuration, OLD.configuration_seq, OLD.snapshot_configuration_version)
       OR (NEW.revision IS DISTINCT FROM OLD.revision
           AND NOT (OLD.revision IS NULL AND NEW.state = 'in_flight'
                    AND (OLD.state = 'starting'
                         OR (OLD.state = 'pending' AND OLD.pending_snapshot IS NOT NULL))))
       OR (NEW.rendered_configuration IS DISTINCT FROM OLD.rendered_configuration AND OLD.rendered_configuration IS NOT NULL)
       OR (OLD.state IN ('starting', 'in_flight') AND NEW.state IN ('pending', 'starting') AND NEW.state <> OLD.state)
       OR (NEW.folded_into_operation_id IS DISTINCT FROM OLD.folded_into_operation_id AND OLD.state <> 'pending')
       OR (NEW.starting_at IS DISTINCT FROM OLD.starting_at AND NOT (OLD.state = 'pending' AND NEW.state = 'starting'))
       OR (NEW.state = 'pending' AND NEW.pending_snapshot IS DISTINCT FROM OLD.pending_snapshot) THEN
        RAISE EXCEPTION 'delivery operation % keeps its identity', OLD.operation_id
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;

-- Name: delivery_operations_name_a_release(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_operations_name_a_release() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    prev TEXT;
BEGIN
    IF NOT public.delivery_is_configuration_kind(NEW.operation_kind) THEN
        prev := current_setting('app.tenant_id', true);
        PERFORM set_config('app.tenant_id', NEW.tenant_id, true);
        PERFORM public.delivery_release_of(NEW.tenant_id, NEW.environment_uid, NEW.operation_id, NEW.release_id);
        PERFORM set_config('app.tenant_id', COALESCE(prev, ''), true);
        RETURN NULL;
    END IF;
    IF NEW.release_id IS NOT NULL THEN
        RAISE EXCEPTION 'configuration change % of environment % names release %, which no change of configuration carries',
            NEW.operation_id, NEW.environment_uid, NEW.release_id USING ERRCODE = 'LD006';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM public.delivery_environments e
                   WHERE e.environment_uid = NEW.environment_uid AND e.tenant_id = NEW.tenant_id
                     AND e.deleted_at IS NULL) THEN
        RAISE EXCEPTION 'configuration change % names environment %, which is not live in tenant %',
            NEW.operation_id, NEW.environment_uid, NEW.tenant_id USING ERRCODE = 'LD001';
    END IF;
    RETURN NULL;
END
$$;

-- Name: delivery_reason_code_fits(text, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_reason_code_fits(p_transition text, p_reason_code text) RETURNS boolean
    LANGUAGE sql IMMUTABLE STRICT
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT CASE p_transition
        WHEN 'pending' THEN p_reason_code = ''
        WHEN 'starting' THEN p_reason_code = ''
        WHEN 'in_flight' THEN p_reason_code = ''
        WHEN 'succeeded' THEN p_reason_code = ''
        WHEN 'failed' THEN p_reason_code IN ('SYNC_TIMEOUT',
            'HEALTH_PROBE_FAILED',
            'IMAGE_PULL_FAILED',
            'ACTIVATION_FAILED',
            'SECRET_SYNC_FAILED',
            'DELIVERY_FAILED',
            'DELIVERY_TIMEOUT',
            'RELEASE_TIMEOUT',
            'ANALYSIS_FAILED',
            'POD_UNHEALTHY',
            'USER_ABORTED',
            'PROGRESS_DEADLINE_EXCEEDED',
            'BUILD_FAILED',
            'BUILD_TIMEOUT',
            'SOURCE_UNAVAILABLE',
            'APP_SPEC_INVALID',
            'BUILD_SUBMIT_FAILED',
            'BUILD_LOST',
            'IMAGE_SIZE_EXCEEDED',
            'CELL_CAPACITY_EXCEEDED',
            'MANIFEST_RENDER_FAILED',
            'PLATFORM_ERROR',
            'ENVIRONMENT_RECOVERING',
            'DELIVERY_OPERATION_CONFLICT')
        WHEN 'cancelled' THEN p_reason_code IN ('CANCELLED_BY_USER', 'ENVIRONMENT_DELETED')
        WHEN 'superseded' THEN p_reason_code = 'SUPERSEDED'
        ELSE false
    END
$$;

-- Name: delivery_record_deletion(text, uuid, uuid, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_record_deletion(p_tenant_id text, p_environment_uid uuid, p_operation_id uuid, p_request_digest text) RETURNS TABLE(replayed boolean, environment_uid uuid, revision bigint, placement_epoch bigint, operation_id uuid, completed boolean)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $_$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;
    del public.delivery_deletions;
    rev public.delivery_revisions;
    op  public.delivery_operations;
    prev TEXT;
    v_snapshot BYTEA := convert_to('{}', 'UTF8');
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_record_deletion');
    -- Under READ COMMITTED only: each statement reads what the lock it waited for let commit,
    -- so the last of two cells confirming at once sees the other's confirmation.
    IF current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION 'delivery_record_deletion runs under READ COMMITTED, not %', current_setting('transaction_isolation')
            USING ERRCODE = 'LD006';
    END IF;
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id, p_request_digest) > 0 THEN
        RAISE EXCEPTION 'delivery_record_deletion takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_request_digest !~ '^[0-9a-f]{64}$' THEN
        RAISE EXCEPTION 'delivery_record_deletion: the request digest is not a hex SHA-256' USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not in tenant %', p_environment_uid, p_tenant_id
            USING ERRCODE = 'LD001';
    END IF;

    -- One deletion per environment. Asked for again, under any operation, it is the one
    -- recorded; the same operation with another request is refused, as a revision is.
    SELECT * INTO del FROM public.delivery_deletions d WHERE d.environment_uid = env.environment_uid;
    IF FOUND THEN
        IF del.operation_id = p_operation_id THEN
            SELECT * INTO rev FROM public.delivery_revisions r
            WHERE r.environment_uid = del.environment_uid AND r.revision = del.revision;
            IF rev.request_digest <> p_request_digest THEN
                RAISE EXCEPTION 'operation % of environment % recorded its deletion with another request',
                    p_operation_id, p_environment_uid USING ERRCODE = 'LD002';
            END IF;
        END IF;
        RETURN QUERY SELECT true, del.environment_uid, del.revision, del.placement_epoch, del.operation_id,
            del.completed_at IS NOT NULL;
        RETURN;
    END IF;
    IF EXISTS (SELECT 1 FROM public.delivery_revisions r
               WHERE r.environment_uid = env.environment_uid AND r.operation_id = p_operation_id) THEN
        RAISE EXCEPTION 'operation % of environment % recorded another revision', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD002';
    END IF;
    IF env.deleted_at IS NOT NULL THEN
        RAISE EXCEPTION 'delivery environment % was deleted without a deletion of the outbox', p_environment_uid
            USING ERRCODE = 'LD001';
    END IF;
    -- A restored database decides nothing until recovery compared it with the cells: the
    -- operation's end and the commands below are refused while the environment recovers
    -- (LD020, 000104 and 000106), and the whole deletion with them.

    -- Two operations that move releases may end here, the pending one and the one in flight,
    -- and each end locks its release and the ACTIVE one (delivery_end_release for a deploy or
    -- a promote, delivery_end_rollback for a rollback). They are locked first, all in id
    -- order, as the project-delete cascade locks them (LockReleaseStatusesByEnv): ending
    -- them one after the other would lock out of that order and could deadlock with it. No
    -- other release is locked, for the reason delivery_end_release gives. A promote's release
    -- is recorded in this environment, so the filter on the environment holds it.
    -- The releases are read under the tenant's scope, which their row security asks for, as
    -- delivery_record_operation_end sets it around delivery_end_release.
    prev := current_setting('app.tenant_id', true);
    PERFORM set_config('app.tenant_id', p_tenant_id, true);
    PERFORM 1 FROM public.releases r
    WHERE r.tenant_id = p_tenant_id AND r.project_id = env.project_id AND r.environment = env.environment
      AND (r.status = 'ACTIVE'
           OR r.id IN (SELECT o.release_id FROM public.delivery_operations o
                       WHERE o.environment_uid = env.environment_uid AND o.operation_kind IN ('deploy', 'promote', 'rollback')
                         AND o.state IN ('pending', 'starting', 'in_flight')))
    ORDER BY r.id
    FOR UPDATE;
    PERFORM set_config('app.tenant_id', COALESCE(prev, ''), true);

    -- The operations that wait end first, each as cancelled with its terminal event: the
    -- pending set's carrier, its members, and the changes folded into the operation in
    -- flight. The operation in flight ends after them: its terminal transition hands its
    -- changes on and starts the pending set (delivery_finish_operation), and an operation
    -- started now could never take a revision (LD040), so nothing may be left to start.
    UPDATE public.delivery_environments e SET pending_operation_id = NULL
    WHERE e.environment_uid = env.environment_uid;
    FOR op IN SELECT * FROM public.delivery_operations o
              WHERE o.environment_uid = env.environment_uid AND o.state = 'pending'
              ORDER BY o.operation_id
              FOR UPDATE
    LOOP
        PERFORM public.delivery_record_operation_end(p_tenant_id, env.environment_uid, op.operation_id,
            'cancelled', 'ENVIRONMENT_DELETED', '', NULL, NULL);
    END LOOP;

    -- The operation in flight, or starting with no revision yet, ends as cancelled, with
    -- its terminal event. A kind the operations table does not carry (000106) has no
    -- terminal to write.
    IF env.inflight_operation_id IS NOT NULL THEN
        SELECT * INTO op FROM public.delivery_operations o
        WHERE o.environment_uid = env.environment_uid AND o.operation_id = env.inflight_operation_id;
        IF FOUND THEN
            PERFORM public.delivery_finish_operation(p_tenant_id, env.environment_uid, op.operation_id, op.revision,
                'cancelled', 'ENVIRONMENT_DELETED', '');
        ELSE
            UPDATE public.delivery_environments e SET inflight_operation_id = NULL, inflight_operation_kind = NULL
            WHERE e.environment_uid = env.environment_uid;
        END IF;
    END IF;

    UPDATE public.delivery_environments e SET last_revision = e.last_revision + 1
    WHERE e.environment_uid = env.environment_uid
    RETURNING * INTO env;
    INSERT INTO public.delivery_revisions (environment_uid, revision, tenant_id, placement_epoch, cell_id,
        operation_id, operation_kind, request_digest, snapshot, snapshot_digest)
    VALUES (env.environment_uid, env.last_revision, env.tenant_id, env.placement_epoch, env.cell_id,
        p_operation_id, 'delete', p_request_digest, v_snapshot, encode(sha256(v_snapshot), 'hex'))
    RETURNING * INTO rev;
    INSERT INTO public.delivery_deletions (environment_uid, tenant_id, operation_id, revision, placement_epoch)
    VALUES (env.environment_uid, env.tenant_id, p_operation_id, rev.revision, rev.placement_epoch)
    RETURNING * INTO del;

    -- The cells that may hold the environment, read before their pending commands go.
    INSERT INTO public.delivery_deletion_cells (environment_uid, cell_id, tenant_id, placement_epoch, revision)
    SELECT env.environment_uid, c.cell_id, env.tenant_id, rev.placement_epoch, rev.revision
    FROM (SELECT env.cell_id AS cell_id
          UNION
          SELECT DISTINCT d.cell_id FROM public.delivery_commands d WHERE d.environment_uid = env.environment_uid) c;

    UPDATE public.delivery_commands c
    SET state = 'superseded', completed_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE c.environment_uid = env.environment_uid AND c.state = 'pending';

    INSERT INTO public.delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
        revision_cell_id, kind, snapshot_digest, next_attempt_at)
    SELECT env.tenant_id, env.environment_uid, p.cell_id, rev.placement_epoch, rev.revision,
        rev.cell_id, 'retire', rev.snapshot_digest, clock_timestamp()
    FROM public.delivery_deletion_cells p
    WHERE p.environment_uid = env.environment_uid;

    RETURN QUERY SELECT false, del.environment_uid, del.revision, del.placement_epoch, del.operation_id, false;
END
$_$;

-- Name: delivery_record_operation_end(text, uuid, uuid, text, text, text, uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_record_operation_end(p_tenant_id text, p_environment_uid uuid, p_operation_id uuid, p_transition text, p_reason_code text, p_reason text, p_superseded_by uuid) RETURNS bigint
    LANGUAGE sql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT public.delivery_record_operation_end(p_tenant_id, p_environment_uid, p_operation_id, p_transition,
        p_reason_code, p_reason, p_superseded_by, NULL)
$$;

-- Name: delivery_record_operation_end(text, uuid, uuid, text, text, text, uuid, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_record_operation_end(p_tenant_id text, p_environment_uid uuid, p_operation_id uuid, p_transition text, p_reason_code text, p_reason text, p_superseded_by uuid, p_failed_kind text) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    env     public.delivery_environments;
    op      public.delivery_operations;
    carrier public.delivery_operations;
    src     public.delivery_environments;
    k       TEXT;
    ev      BIGINT;
    prev    TEXT;
    is_cfg  BOOLEAN;
BEGIN
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid;
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id;
    is_cfg := public.delivery_is_configuration_kind(op.operation_kind);
    k := 'delivery/' || op.environment_uid::text || '/' || op.operation_id::text || '/' || p_transition;
    IF op.folded_into_operation_id IS NOT NULL AND p_transition IN ('succeeded', 'failed') THEN
        SELECT * INTO carrier FROM public.delivery_operations c
        WHERE c.environment_uid = op.environment_uid AND c.operation_id = op.folded_into_operation_id;
    END IF;
    IF op.source_environment_uid IS NOT NULL THEN
        SELECT * INTO src FROM public.delivery_environments s WHERE s.environment_uid = op.source_environment_uid;
    END IF;
    prev := current_setting('app.tenant_id', true);
    PERFORM set_config('app.tenant_id', p_tenant_id, true);
    INSERT INTO public.platform_events (idempotency_key, event_type, tenant_id, correlation_id, payload, source)
    VALUES (k, public.delivery_terminal_event_type(op.operation_kind, p_transition), p_tenant_id, op.correlation_id,
        jsonb_strip_nulls(jsonb_build_object(
            'event', public.delivery_terminal_event_type(op.operation_kind, p_transition),
            'deploy_id', op.operation_id,
            'operation_id', op.operation_id,
            'operation', op.operation_kind,
            'project', env.project_id,
            'environment', env.environment,
            'environment_uid', env.environment_uid,
            'revision', COALESCE(op.revision, carrier.revision),
            'release_id', op.release_id,
            'source_environment', src.environment,
            'folded_into', carrier.operation_id,
            'failed_kind', p_failed_kind,
            'superseded_by', p_superseded_by,
            'status', CASE p_transition WHEN 'succeeded' THEN 'success' ELSE p_transition END,
            'reason_code', NULLIF(p_reason_code, ''),
            'reason', NULLIF(p_reason, ''),
            'occurred_at', to_char(clock_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')))
        -- After the strip, which is recursive: a null the change asked for stays in it.
        || CASE WHEN is_cfg THEN jsonb_build_object('configuration', op.configuration) ELSE '{}'::jsonb END,
        'loop-runtime-api')
    RETURNING id INTO ev;
    IF op.operation_kind IN ('deploy', 'promote') THEN
        PERFORM public.delivery_end_release(p_tenant_id, p_environment_uid, p_operation_id, op.release_id,
            p_transition);
    ELSIF op.operation_kind = 'rollback' THEN
        PERFORM public.delivery_end_rollback(p_tenant_id, p_environment_uid, p_operation_id, op.release_id,
            p_transition, p_reason_code, p_reason);
    ELSIF op.operation_kind = 'remove_app' AND p_transition = 'succeeded' THEN
        PERFORM public.delivery_end_removal(p_tenant_id, p_environment_uid, op.release_id);
    END IF;
    PERFORM set_config('app.tenant_id', COALESCE(prev, ''), true);
    UPDATE public.delivery_operations o
    SET state = p_transition, reason_code = p_reason_code, reason = p_reason,
        terminal_event_key = k, terminal_event_id = ev, finished_at = clock_timestamp(),
        pending_snapshot = NULL, superseded_by = p_superseded_by,
        folded_into_operation_id = CASE WHEN p_transition IN ('succeeded', 'failed')
                                        THEN o.folded_into_operation_id END
    WHERE o.environment_uid = op.environment_uid AND o.operation_id = op.operation_id;
    RETURN ev;
END
$$;

-- Name: delivery_record_revision(text, uuid, uuid, text, text, bytea); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_record_revision(p_tenant_id text, p_environment_uid uuid, p_operation_id uuid, p_operation_kind text, p_request_digest text, p_snapshot bytea) RETURNS TABLE(replayed boolean, environment_uid uuid, revision bigint, placement_epoch bigint, cell_id text, operation_id uuid, operation_kind text, request_digest text, snapshot_digest text)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;
    rev public.delivery_revisions;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_record_revision');
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id, p_operation_kind, p_request_digest, p_snapshot) > 0 THEN
        RAISE EXCEPTION 'delivery_record_revision takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    -- What the outbox carries today: each kind delivers the whole revision to the
    -- environment's cell. A compensation must restore what was ACTIVE before the operation
    -- it cancels (the model's CommitCancel), which the outbox cannot know yet.
    IF p_operation_kind NOT IN ('deploy', 'rollback', 'promote', 'scale',
        'domain', 'pause', 'resume', 'remove_app', 'run_definition') THEN
        RAISE EXCEPTION 'delivery outbox does not carry operation kind %', p_operation_kind
            USING ERRCODE = 'LD005';
    END IF;
    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = p_environment_uid AND e.deleted_at IS NULL
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not live in tenant %', p_environment_uid, p_tenant_id
            USING ERRCODE = 'LD001';
    END IF;
    -- A restored database decides nothing until recovery compared it with the cell: not
    -- even the replay of an operation, which the restore may have lost.
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no revision until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;

    SELECT * INTO rev FROM public.delivery_revisions r
    WHERE r.tenant_id = p_tenant_id AND r.environment_uid = p_environment_uid AND r.operation_id = p_operation_id;
    IF FOUND THEN
        IF NOT COALESCE(rev.request_digest = p_request_digest AND rev.operation_kind = p_operation_kind, false) THEN
            RAISE EXCEPTION 'operation % of environment % recorded revision % as % with another request',
                p_operation_id, p_environment_uid, rev.revision, rev.operation_kind
                USING ERRCODE = 'LD002';
        END IF;
        RETURN QUERY SELECT true, rev.environment_uid, rev.revision, rev.placement_epoch, rev.cell_id,
            rev.operation_id, rev.operation_kind, rev.request_digest, rev.snapshot_digest;
        RETURN;
    END IF;

    -- An operation that ended without a revision (cancelled or superseded while it waited)
    -- keeps its ID: a revision under it could be neither settled nor finished.
    IF EXISTS (SELECT 1 FROM public.delivery_operations o
               WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id) THEN
        RAISE EXCEPTION 'operation % of environment % was recorded as an operation, not a revision', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD002';
    END IF;
    IF env.inflight_operation_id IS NOT NULL THEN
        RAISE EXCEPTION 'environment % runs operation %', p_environment_uid, env.inflight_operation_id
            USING ERRCODE = 'LD003';
    END IF;
    rev := public.delivery_append_revision(env.environment_uid, p_operation_id, p_operation_kind,
        p_request_digest, p_snapshot);

    RETURN QUERY SELECT false, rev.environment_uid, rev.revision, rev.placement_epoch, rev.cell_id,
        rev.operation_id, rev.operation_kind, rev.request_digest, rev.snapshot_digest;
END
$$;

-- Name: delivery_environments; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.delivery_environments (
    environment_uid uuid DEFAULT gen_random_uuid() NOT NULL,
    tenant_id text NOT NULL,
    project_id text NOT NULL,
    environment text NOT NULL,
    cell_id text NOT NULL,
    placement_epoch bigint DEFAULT 1 NOT NULL,
    last_revision bigint DEFAULT 0 NOT NULL,
    inflight_operation_id uuid,
    inflight_operation_kind text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone,
    recovery_mode text DEFAULT 'serving'::text NOT NULL,
    active_revision bigint,
    pending_operation_id uuid,
    configuration_version bigint DEFAULT 0 NOT NULL,
    CONSTRAINT delivery_environments_configuration_version_check CHECK ((configuration_version >= 0)),
    CONSTRAINT delivery_environments_environment_uid_check CHECK ((environment_uid <> '00000000-0000-0000-0000-000000000000'::uuid)),
    CONSTRAINT delivery_environments_inflight_pair CHECK (((inflight_operation_id IS NULL) = (inflight_operation_kind IS NULL))),
    CONSTRAINT delivery_environments_last_revision_check CHECK ((last_revision >= 0)),
    CONSTRAINT delivery_environments_pending_behind_inflight CHECK (((pending_operation_id IS NULL) OR (inflight_operation_id IS NOT NULL))),
    CONSTRAINT delivery_environments_placement_epoch_check CHECK ((placement_epoch >= 1)),
    CONSTRAINT delivery_environments_recovery_mode_check CHECK ((recovery_mode = ANY (ARRAY['serving'::text, 'recovering'::text, 'recovery_required'::text])))
);

ALTER TABLE ONLY public.delivery_environments FORCE ROW LEVEL SECURITY;

-- Name: delivery_register_environment(text, text, text, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_register_environment(p_tenant_id text, p_project_id text, p_environment text, p_cell_id text) RETURNS SETOF public.delivery_environments
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_register_environment');
    IF num_nulls(p_tenant_id, p_project_id, p_environment, p_cell_id) > 0 THEN
        RAISE EXCEPTION 'delivery_register_environment takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    RETURN QUERY
    INSERT INTO public.delivery_environments (tenant_id, project_id, environment, cell_id)
    VALUES (p_tenant_id, p_project_id, p_environment, p_cell_id)
    ON CONFLICT (tenant_id, project_id, environment) WHERE deleted_at IS NULL
    DO UPDATE SET last_revision = public.delivery_environments.last_revision
    RETURNING *;
END
$$;

-- Name: delivery_release_of(text, uuid, uuid, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_release_of(p_tenant_id text, p_environment_uid uuid, p_operation_id uuid, p_release_id text) RETURNS text
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    env public.delivery_environments;
    rel public.releases;
BEGIN
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid;
    SELECT * INTO rel FROM public.releases r WHERE r.id = p_release_id AND r.tenant_id = p_tenant_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'deploy % of environment % names release %, which tenant % does not have', p_operation_id,
            p_environment_uid, p_release_id, p_tenant_id USING ERRCODE = 'LD037';
    END IF;
    IF (rel.project_id, rel.environment) IS DISTINCT FROM (env.project_id, env.environment) THEN
        RAISE EXCEPTION 'deploy % of environment %/% names release % of %/%', p_operation_id,
            env.project_id, env.environment, rel.id, rel.project_id, rel.environment USING ERRCODE = 'LD036';
    END IF;
    RETURN rel.status;
END
$$;

-- Name: delivery_render_changes(uuid, uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_render_changes(p_environment_uid uuid, p_operation_id uuid) RETURNS jsonb
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT CASE WHEN public.delivery_is_configuration_kind(o.operation_kind)
                THEN public.delivery_set_changes(p_environment_uid, p_operation_id)
                ELSE public.delivery_desired_changes(p_environment_uid) END
    FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id
$$;

-- Name: delivery_render_input(uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_render_input(p_environment_uid uuid) RETURNS TABLE(tenant_id text, operation_id uuid, operation_kind text, release_id text, changes jsonb, configurations jsonb, starting_at timestamp with time zone, started_for double precision)
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    WITH op AS (
        SELECT o.* FROM public.delivery_operations o
        JOIN public.delivery_environments e ON e.environment_uid = o.environment_uid
            AND e.inflight_operation_id = o.operation_id
        WHERE o.environment_uid = p_environment_uid AND o.state = 'starting'
    ), ch AS (
        SELECT op.*, public.delivery_render_changes(op.environment_uid, op.operation_id) AS changes FROM op
    )
    SELECT ch.tenant_id, ch.operation_id, ch.operation_kind,
        COALESCE(ch.release_id, public.delivery_served_release(ch.environment_uid)), ch.changes,
        COALESCE((SELECT jsonb_agg(jsonb_build_object('kind', c.operation_kind, 'operation_id', c.operation_id,
                     'configuration', c.configuration) ORDER BY c.configuration_seq)
                  FROM public.delivery_operations c
                  WHERE c.environment_uid = ch.environment_uid
                    AND c.operation_id IN (SELECT v::uuid FROM jsonb_each_text(ch.changes) AS j(k, v))), '[]'),
        ch.starting_at, extract(epoch FROM now() - ch.starting_at)::double precision
    FROM ch
$$;

-- Name: delivery_render_operation(uuid, uuid, jsonb, bytea); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_render_operation(p_environment_uid uuid, p_operation_id uuid, p_changes jsonb, p_snapshot bytea) RETURNS TABLE(outcome text, revision bigint)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;
    op  public.delivery_operations;
    rev public.delivery_revisions;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_render_operation');
    IF num_nulls(p_environment_uid, p_operation_id, p_changes, p_snapshot) > 0 THEN
        RAISE EXCEPTION 'delivery_render_operation takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is unknown', p_environment_uid USING ERRCODE = 'LD001';
    END IF;
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no render until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'operation % is unknown to environment %', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD030';
    END IF;
    IF env.inflight_operation_id IS DISTINCT FROM op.operation_id OR op.state NOT IN ('starting', 'in_flight') THEN
        RETURN QUERY SELECT 'not_starting'::text, op.revision;
        RETURN;
    END IF;
    IF op.state = 'in_flight' THEN
        SELECT * INTO rev FROM public.delivery_revisions r
        WHERE r.environment_uid = op.environment_uid AND r.revision = op.revision;
        IF rev.snapshot_digest = encode(sha256(p_snapshot), 'hex') AND op.rendered_configuration = p_changes THEN
            RETURN QUERY SELECT 'replayed'::text, op.revision;
        ELSE
            RETURN QUERY SELECT 'not_starting'::text, op.revision;
        END IF;
        RETURN;
    END IF;
    IF public.delivery_render_changes(p_environment_uid, p_operation_id) IS DISTINCT FROM p_changes THEN
        RETURN QUERY SELECT 'changed'::text, NULL::bigint;
        RETURN;
    END IF;
    IF cardinality(public.delivery_required_components(p_snapshot)) > 64 THEN
        RAISE EXCEPTION 'the snapshot of operation % holds more than 64 components', p_operation_id
            USING ERRCODE = 'check_violation';
    END IF;
    rev := public.delivery_append_revision(env.environment_uid, op.operation_id, op.operation_kind,
        op.request_digest, p_snapshot);
    UPDATE public.delivery_operations o
    SET state = 'in_flight', revision = rev.revision, rendered_configuration = p_changes
    WHERE o.environment_uid = op.environment_uid AND o.operation_id = op.operation_id;
    RETURN QUERY SELECT 'rendered'::text, rev.revision;
END
$$;

-- Name: delivery_report_status(text, uuid, bigint, text, bigint, bigint, bigint, bigint, boolean, text, uuid, bigint, jsonb); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_report_status(p_cell_id text, p_environment_uid uuid, p_version bigint, p_resource_uid text, p_epoch bigint, p_revision bigint, p_generation bigint, p_observed_generation bigint, p_ready boolean, p_snapshot_digest text, p_session_id uuid, p_report_seq bigint, p_components jsonb) RETURNS text
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $_$
DECLARE
    st public.delivery_cell_states;
    obs public.delivery_cell_observations;
    op UUID;
    outcome TEXT;
    observed BOOLEAN;
    now_ TIMESTAMPTZ;
    taken_in BIGINT;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_report_status');
    IF num_nulls(p_cell_id, p_environment_uid, p_version, p_resource_uid, p_epoch, p_revision,
                 p_generation, p_observed_generation, p_ready, p_snapshot_digest,
                 p_session_id, p_report_seq, p_components) > 0 THEN
        RAISE EXCEPTION 'delivery_report_status takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    -- Version 0 is what delivery_status_versions returns before the first acknowledgement;
    -- a status at it is stale, not malformed.
    IF p_resource_uid = '' OR octet_length(p_resource_uid) > 128 OR p_version < 0 OR p_epoch < 1
       OR p_revision < 1 OR p_generation < 1 OR p_observed_generation < 0
       OR p_snapshot_digest !~ '^[0-9a-f]{64}$' OR p_report_seq < 1
       OR jsonb_typeof(p_components) <> 'array' OR jsonb_array_length(p_components) > 64 THEN
        RAISE EXCEPTION 'delivery_report_status: an empty UID or one above 128 bytes, a version below 0, an epoch, revision or generation below 1, an observed generation below 0, a digest that is not hex SHA-256, a report below 1, or components that are not an array of at most 64'
            USING ERRCODE = 'LD006';
    END IF;
    -- Each component as the release's status holds it (operators/api/v1, ComponentStatus):
    -- the seven fields and no other, the names unique.
    IF EXISTS (SELECT 1 FROM jsonb_array_elements(p_components) e(c)
               WHERE NOT public.delivery_component_is_whole(c))
       OR (SELECT count(DISTINCT c->>'name') FROM jsonb_array_elements(p_components) e(c))
          <> jsonb_array_length(p_components) THEN
        RAISE EXCEPTION 'delivery_report_status: a component that is not the seven fields of a release component, or a repeated name'
            USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id
    FOR UPDATE;
    IF NOT FOUND OR st.status_version <> p_version OR st.acked_revision <> p_revision THEN
        RETURN 'stale';
    END IF;
    -- As in 000103: the acknowledged command of (p_epoch, p_revision) holds the epoch and
    -- the manifests.
    IF NOT EXISTS (SELECT 1 FROM public.delivery_commands c
                   WHERE c.environment_uid = p_environment_uid AND c.cell_id = p_cell_id
                     AND c.placement_epoch = p_epoch AND c.revision = p_revision
                     AND c.kind = 'apply' AND c.state = 'acknowledged'
                     AND c.snapshot_digest = p_snapshot_digest) THEN
        RETURN 'stale';
    END IF;
    -- The cell's row, after the environment's as every function of the outbox takes them.
    -- The status is of the session it was taken in when it names one of that session's
    -- reports; only such a status certifies (000107).
    SELECT * INTO obs FROM public.delivery_cell_observations o WHERE o.cell_id = p_cell_id FOR UPDATE;
    observed := FOUND;
    IF observed THEN
        now_ := GREATEST(clock_timestamp(), obs.clock_high_water);
        UPDATE public.delivery_cell_observations o SET clock_high_water = now_ WHERE o.cell_id = p_cell_id;
        IF obs.session_id = p_session_id AND p_report_seq BETWEEN obs.session_first_seq AND obs.report_seq THEN
            taken_in := obs.observation_session;
        END IF;
    END IF;
    -- A status of a report before the latest one of its session a status of the
    -- environment named is a message the cell overtook: it replaces nothing (a Ready read
    -- before a status not Ready would otherwise certify). The latest report is kept
    -- whatever the status's outcome, unchanged included.
    IF taken_in IS NOT NULL THEN
        IF st.evidence_session = taken_in AND p_report_seq < st.evidence_seq THEN
            RETURN 'stale';
        END IF;
        UPDATE public.delivery_cell_states s
        SET evidence_session = taken_in, evidence_seq = p_report_seq
        WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id;
    END IF;
    -- The same content in the same session is unchanged, unless a certification request is
    -- newer than the version the status held was accepted from: then it is taken again, from
    -- the version handed out after the request (ActivationDecision.tla Accept). Once taken
    -- from it, the request is no longer newer.
    IF (st.status_uid, st.status_generation, st.status_observed_generation, st.status_ready,
        st.status_digest, st.status_components, st.status_session)
       IS NOT DISTINCT FROM
       (p_resource_uid, p_generation, p_observed_generation, p_ready, p_snapshot_digest, p_components, taken_in)
       AND NOT EXISTS (SELECT 1 FROM public.delivery_certification_requests q
                       WHERE q.environment_uid = p_environment_uid AND q.status_version > st.status_base_version) THEN
        outcome := 'unchanged';
    ELSE
        UPDATE public.delivery_cell_states s
        SET status_version = s.status_version + 1, status_uid = p_resource_uid, status_epoch = p_epoch,
            status_revision = p_revision, status_generation = p_generation,
            status_observed_generation = p_observed_generation, status_ready = p_ready,
            status_digest = p_snapshot_digest, status_components = p_components, status_session = taken_in,
            status_received_at = clock_timestamp(), status_base_version = p_version,
            updated_at = clock_timestamp()
        WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id;
        outcome := 'accepted';
    END IF;

    -- The progress deadline. The status counts only in the session's latest report and
    -- while the cell is observed; it then keeps the cell observed. It counts for the
    -- operation in flight only when the cell acknowledged that operation's revision, and
    -- not in a report that said the environment could not be observed. It counts the time
    -- from the last report counted in the same session to this one; the first report of
    -- a session gets no credit, and the first status of an operation starts its slice at
    -- its own arrival, after the acknowledgement.
    IF NOT observed OR obs.session_id <> p_session_id OR obs.report_seq <> p_report_seq
       OR obs.seen_at < now_ - obs.observation_timeout THEN
        RETURN outcome;
    END IF;
    UPDATE public.delivery_cell_observations o
    SET seen_at = now_, updated_at = clock_timestamp()
    WHERE o.cell_id = p_cell_id;
    IF st.unobservable_session = obs.observation_session AND st.unobservable_seq >= p_report_seq THEN
        RETURN outcome;
    END IF;
    SELECT e.inflight_operation_id INTO op FROM public.delivery_environments e
    JOIN public.delivery_revisions r ON r.environment_uid = e.environment_uid
        AND r.revision = st.acked_revision AND r.operation_id = e.inflight_operation_id
    WHERE e.environment_uid = p_environment_uid;
    IF op IS NULL THEN
        RETURN outcome;
    END IF;
    UPDATE public.delivery_cell_states s
    SET progress_consumed = CASE
            WHEN st.progress_operation_id IS DISTINCT FROM op THEN interval '0'
            -- After an unavailable report there is no instant: GREATEST skips the NULL, so
            -- nothing is added, and the slice starts at this report.
            WHEN st.progress_counted_session = obs.observation_session
            THEN st.progress_consumed + GREATEST(obs.reported_at - st.progress_counted_at, interval '0')
            ELSE st.progress_consumed END,
        progress_counted_at = CASE
            WHEN st.progress_operation_id IS DISTINCT FROM op THEN GREATEST(obs.reported_at, now_)
            WHEN st.progress_counted_session = obs.observation_session
            THEN GREATEST(st.progress_counted_at, obs.reported_at)
            ELSE obs.reported_at END,
        progress_operation_id = op,
        progress_counted_session = obs.observation_session, progress_counted_seq = p_report_seq,
        updated_at = clock_timestamp()
    WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id;
    RETURN outcome;
END
$_$;

-- Name: delivery_report_unobservable(text, uuid, uuid, bigint, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_report_unobservable(p_cell_id text, p_environment_uid uuid, p_session_id uuid, p_report_seq bigint, p_reason text) RETURNS text
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    st public.delivery_cell_states;
    obs public.delivery_cell_observations;
    now_ TIMESTAMPTZ;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_report_unobservable');
    IF num_nulls(p_cell_id, p_environment_uid, p_session_id, p_report_seq, p_reason) > 0 THEN
        RAISE EXCEPTION 'delivery_report_unobservable takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_report_seq < 1 OR p_reason NOT IN ('DUPLICATE_REGISTRATION',
            'APP_NAMESPACE_AMBIGUOUS', 'RELEASE_MISSING', 'READ_FAILED') THEN
        RAISE EXCEPTION 'delivery_report_unobservable: report % must be at least 1 and % a reason',
            p_report_seq, p_reason USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RETURN 'stale';
    END IF;
    SELECT * INTO obs FROM public.delivery_cell_observations o WHERE o.cell_id = p_cell_id FOR UPDATE;
    IF FOUND THEN
        now_ := GREATEST(clock_timestamp(), obs.clock_high_water);
        UPDATE public.delivery_cell_observations o SET clock_high_water = now_ WHERE o.cell_id = p_cell_id;
    END IF;
    IF obs.cell_id IS NULL OR obs.session_id <> p_session_id OR p_report_seq > obs.report_seq
       OR p_report_seq < obs.session_first_seq
       OR (st.progress_counted_session = obs.observation_session AND st.progress_counted_seq >= p_report_seq) THEN
        RETURN 'stale';
    END IF;
    IF p_report_seq = obs.report_seq AND obs.seen_at >= now_ - obs.observation_timeout THEN
        UPDATE public.delivery_cell_observations o
        SET seen_at = now_, updated_at = clock_timestamp()
        WHERE o.cell_id = p_cell_id;
    END IF;
    UPDATE public.delivery_cell_states s
    SET unobservable_session = obs.observation_session,
        unobservable_seq = CASE WHEN st.unobservable_session = obs.observation_session
            THEN GREATEST(st.unobservable_seq, p_report_seq) ELSE p_report_seq END,
        unobservable_reason = CASE WHEN st.unobservable_session = obs.observation_session
                AND st.unobservable_seq > p_report_seq THEN st.unobservable_reason ELSE p_reason END,
        progress_counted_at = NULL,
        updated_at = clock_timestamp()
    WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id;
    RETURN 'taken';
END
$$;

-- Name: delivery_request_certification(uuid, double precision); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_request_certification(p_environment_uid uuid, p_validity_seconds double precision) RETURNS TABLE(outcome text, request_id uuid, operation_id uuid, revision bigint, issued_at timestamp with time zone, valid_until timestamp with time zone)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;
    rev public.delivery_revisions;
    st  public.delivery_cell_states;
    obs public.delivery_cell_observations;
    q   public.delivery_certification_requests;
    op  public.delivery_operations;
    now_ TIMESTAMPTZ;
    v   BIGINT;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_request_certification');
    IF num_nulls(p_environment_uid, p_validity_seconds) > 0 THEN
        RAISE EXCEPTION 'delivery_request_certification takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_validity_seconds <= 0 OR p_validity_seconds > 300 THEN
        RAISE EXCEPTION 'delivery_request_certification: a validity of % s is not above 0 and at most 300', p_validity_seconds
            USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is unknown', p_environment_uid USING ERRCODE = 'LD001';
    END IF;
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no certification until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;
    IF env.inflight_operation_id IS NULL THEN
        RETURN QUERY SELECT 'stale'::text, NULL::uuid, NULL::uuid, NULL::bigint, NULL::timestamptz, NULL::timestamptz;
        RETURN;
    END IF;
    -- Only an operation of 000106 ends by a terminal: a revision recorded without one ends
    -- by its settlement, and no request is issued for it. The operation the environment
    -- holds in flight is in flight: its terminal clears the environment's pointer.
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = env.inflight_operation_id;
    IF NOT FOUND THEN
        RETURN QUERY SELECT 'stale'::text, NULL::uuid, NULL::uuid, NULL::bigint, NULL::timestamptz, NULL::timestamptz;
        RETURN;
    END IF;
    SELECT * INTO rev FROM public.delivery_revisions r
    WHERE r.environment_uid = p_environment_uid AND r.revision = op.revision;
    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = p_environment_uid AND s.cell_id = rev.cell_id
    FOR UPDATE;
    IF NOT FOUND OR st.acked_revision <> rev.revision THEN
        RETURN QUERY SELECT 'not_acknowledged'::text, NULL::uuid, env.inflight_operation_id, rev.revision,
            NULL::timestamptz, NULL::timestamptz;
        RETURN;
    END IF;
    SELECT * INTO obs FROM public.delivery_cell_observations o WHERE o.cell_id = rev.cell_id FOR UPDATE;
    -- A cell's first report still uncommitted is not seen: the request answers that the
    -- cell is not observed, and the activator asks again.
    IF obs.cell_id IS NOT NULL THEN
        now_ := GREATEST(clock_timestamp(), obs.clock_high_water);
        UPDATE public.delivery_cell_observations o SET clock_high_water = now_ WHERE o.cell_id = obs.cell_id;
    END IF;
    IF obs.cell_id IS NULL OR obs.seen_at < now_ - obs.observation_timeout THEN
        RETURN QUERY SELECT 'observation_unavailable'::text, NULL::uuid, env.inflight_operation_id, rev.revision,
            NULL::timestamptz, NULL::timestamptz;
        RETURN;
    END IF;
    SELECT * INTO q FROM public.delivery_certification_requests c
    WHERE c.environment_uid = p_environment_uid AND c.operation_id = op.operation_id
      AND c.observation_session = obs.observation_session AND c.valid_until >= now_
    ORDER BY c.issued_at DESC LIMIT 1;
    IF FOUND THEN
        RETURN QUERY SELECT 'current'::text, q.request_id, q.operation_id, q.revision, q.issued_at, q.valid_until;
        RETURN;
    END IF;
    -- A version is only learnt from delivery_status_versions, a call of its own: no worker
    -- reads it in the transaction that moved it, so a version a rolled back transaction
    -- moved to was never handed out (the worker has no SELECT on the cell states or on the
    -- requests).
    UPDATE public.delivery_cell_states s
    SET status_version = s.status_version + 1, updated_at = clock_timestamp()
    WHERE s.environment_uid = st.environment_uid AND s.cell_id = st.cell_id
    RETURNING s.status_version INTO v;
    INSERT INTO public.delivery_certification_requests AS c (environment_uid, tenant_id, operation_id, revision,
        cell_id, observation_session, status_version, issued_at, valid_until)
    VALUES (p_environment_uid, env.tenant_id, op.operation_id, rev.revision, rev.cell_id,
        obs.observation_session, v, now_, now_ + make_interval(secs => p_validity_seconds))
    RETURNING * INTO q;
    RETURN QUERY SELECT 'issued'::text, q.request_id, q.operation_id, q.revision, q.issued_at, q.valid_until;
END
$$;

-- Name: delivery_request_operation(text, uuid, uuid, text, text, bytea, text, uuid, text, jsonb, bigint); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_request_operation(p_tenant_id text, p_environment_uid uuid, p_operation_id uuid, p_operation_kind text, p_request_digest text, p_snapshot bytea, p_release_id text, p_source_environment_uid uuid, p_correlation_id text, p_configuration jsonb, p_configuration_version bigint) RETURNS TABLE(outcome text, state text, revision bigint, superseded_operation_ids uuid[])
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
#variable_conflict use_column
DECLARE
    env     public.delivery_environments;
    op      public.delivery_operations;
    inf     public.delivery_operations;
    pend    public.delivery_operations;
    busy    public.delivery_operations;
    asked   TEXT;
    prev    TEXT;
    rel_status TEXT;
    rev     public.delivery_revisions;
    is_cfg  BOOLEAN;
    release TEXT := NULLIF(p_release_id, '');
    config  JSONB := COALESCE(p_configuration, '{}');
    seq     BIGINT;
    changes JSONB;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_request_operation');
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id, p_operation_kind, p_request_digest) > 0 THEN
        RAISE EXCEPTION 'delivery_request_operation takes no NULL tenant, environment, operation, kind or digest'
            USING ERRCODE = 'LD006';
    END IF;
    IF p_operation_kind NOT IN ('deploy', 'rollback', 'promote', 'scale', 'pause', 'resume', 'domain', 'remove_app') THEN
        RAISE EXCEPTION 'delivery_request_operation does not start operation kind %', p_operation_kind
            USING ERRCODE = 'LD005';
    END IF;
    is_cfg := public.delivery_is_configuration_kind(p_operation_kind);
    IF p_operation_id = '00000000-0000-0000-0000-000000000000'::uuid
       OR octet_length(p_correlation_id) > 128
       OR (p_operation_kind = 'promote') <> (p_source_environment_uid IS NOT NULL)
       OR p_source_environment_uid = p_environment_uid
       OR jsonb_typeof(config) <> 'object' OR octet_length(config::text) > 65536
       OR is_cfg <> (release IS NULL) OR octet_length(release) > 128
       OR is_cfg <> (config <> '{}')
       OR (is_cfg AND (p_snapshot IS NOT NULL OR p_configuration_version IS NOT NULL))
       OR (p_snapshot IS NULL) <> (p_configuration_version IS NULL) THEN
        RAISE EXCEPTION 'delivery_request_operation: the zero operation ID, a long correlation ID, a source for a kind other than promote or none for a promote, a release, snapshot or configuration the kind does not carry, or a snapshot without its configuration version'
            USING ERRCODE = 'LD006';
    END IF;
    IF p_operation_kind = 'remove_app'
       AND (p_snapshot IS NULL OR cardinality(public.delivery_required_components(p_snapshot)) > 0) THEN
        RAISE EXCEPTION 'remove_app % carries no snapshot or one with a component: it removes the environment''s last app, so its revision is empty',
            p_operation_id USING ERRCODE = 'LD006';
    END IF;

    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = p_environment_uid AND e.deleted_at IS NULL
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not live in tenant %', p_environment_uid, p_tenant_id
            USING ERRCODE = 'LD001';
    END IF;
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no operation until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;

    -- A repetition: the same request answers where the operation stands; another is refused.
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id;
    IF FOUND THEN
        asked := op.request_digest;
        IF asked IS NULL THEN
            SELECT r.request_digest INTO asked FROM public.delivery_revisions r
            WHERE r.environment_uid = op.environment_uid AND r.revision = op.revision;
        END IF;
        IF NOT COALESCE(op.operation_kind = p_operation_kind AND asked = p_request_digest
                        AND op.release_id IS NOT DISTINCT FROM release
                        AND op.source_environment_uid IS NOT DISTINCT FROM p_source_environment_uid
                        AND op.configuration = config, false) THEN
            RAISE EXCEPTION 'operation % of environment % was asked for with another request', p_operation_id, p_environment_uid
                USING ERRCODE = 'LD002';
        END IF;
        RETURN QUERY SELECT 'replayed'::text, op.state, op.revision,
            ARRAY(SELECT s.operation_id FROM public.delivery_operations s
                  WHERE s.environment_uid = op.environment_uid AND s.superseded_by = op.operation_id
                  ORDER BY s.finished_at, s.operation_id);
        RETURN;
    END IF;
    IF EXISTS (SELECT 1 FROM public.delivery_revisions r
               WHERE r.environment_uid = p_environment_uid AND r.operation_id = p_operation_id) THEN
        RAISE EXCEPTION 'operation % of environment % recorded a revision with another request', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD002';
    END IF;
    IF p_operation_kind = 'remove_app' THEN
        -- A removal waits for nothing: a removal pending behind a deploy would undo that
        -- deploy once it started, because its snapshot is the ACTIVE release without the app.
        SELECT * INTO busy FROM public.delivery_operations o
        WHERE o.environment_uid = p_environment_uid
          AND o.operation_id IN (env.inflight_operation_id, env.pending_operation_id)
        ORDER BY o.operation_id = env.inflight_operation_id DESC LIMIT 1;
        IF FOUND THEN
            RAISE EXCEPTION 'operation % (%) of environment % is %: wait for it to end and ask for the removal again',
                busy.operation_id, busy.operation_kind, p_environment_uid, replace(busy.state, '_', ' ')
                USING ERRCODE = 'LD003';
        END IF;
        prev := current_setting('app.tenant_id', true);
        PERFORM set_config('app.tenant_id', p_tenant_id, true);
        SELECT r.status INTO rel_status FROM public.releases r
        WHERE r.id = release AND r.tenant_id = p_tenant_id
          AND r.project_id = env.project_id AND r.environment = env.environment;
        PERFORM set_config('app.tenant_id', COALESCE(prev, ''), true);
        IF rel_status IS DISTINCT FROM 'ACTIVE' OR p_configuration_version <> env.configuration_version THEN
            RAISE EXCEPTION 'remove_app % was rendered from release % (now %) at configuration version % (now %): render it again from the environment''s ACTIVE release',
                p_operation_id, release, COALESCE(rel_status, 'not of the environment'), p_configuration_version,
                env.configuration_version USING ERRCODE = 'LD044';
        END IF;
    END IF;
    IF p_snapshot IS NOT NULL AND cardinality(public.delivery_required_components(p_snapshot)) > 64 THEN
        RAISE EXCEPTION 'the snapshot of operation % holds more than 64 components', p_operation_id
            USING ERRCODE = 'check_violation';
    END IF;
    IF p_source_environment_uid IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM public.delivery_environments s
        WHERE s.environment_uid = p_source_environment_uid AND s.tenant_id = p_tenant_id) THEN
        RAISE EXCEPTION 'source environment % is not in tenant %', p_source_environment_uid, p_tenant_id
            USING ERRCODE = 'LD001';
    END IF;

    IF is_cfg THEN
        UPDATE public.delivery_environments e SET configuration_version = e.configuration_version + 1
        WHERE e.environment_uid = p_environment_uid
        RETURNING e.configuration_version INTO seq;
    END IF;

    IF env.inflight_operation_id IS NULL THEN
        IF p_snapshot IS NOT NULL AND p_configuration_version = env.configuration_version THEN
            changes := public.delivery_desired_changes(p_environment_uid);
            rev := public.delivery_append_revision(env.environment_uid, p_operation_id, p_operation_kind,
                p_request_digest, p_snapshot);
            INSERT INTO public.delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
                revision, release_id, source_environment_uid, correlation_id, request_digest, rendered_configuration)
            VALUES (p_environment_uid, p_operation_id, p_tenant_id, p_operation_kind, rev.revision, release,
                p_source_environment_uid, NULLIF(p_correlation_id, ''), p_request_digest, changes);
            RETURN QUERY SELECT 'started'::text, 'in_flight'::text, rev.revision, ARRAY[]::uuid[];
            RETURN;
        END IF;
        INSERT INTO public.delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
            release_id, source_environment_uid, correlation_id, state, request_digest, configuration,
            configuration_seq, starting_at)
        VALUES (p_environment_uid, p_operation_id, p_tenant_id, p_operation_kind, release,
            p_source_environment_uid, NULLIF(p_correlation_id, ''), 'starting', p_request_digest, config, seq,
            clock_timestamp());
        UPDATE public.delivery_environments e
        SET inflight_operation_id = p_operation_id, inflight_operation_kind = p_operation_kind
        WHERE e.environment_uid = p_environment_uid;
        RETURN QUERY SELECT 'started'::text, 'starting'::text, NULL::bigint, ARRAY[]::uuid[];
        RETURN;
    END IF;

    SELECT * INTO inf FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = env.inflight_operation_id
    FOR UPDATE;
    SELECT * INTO pend FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.state = 'pending' AND o.folded_into_operation_id IS NULL
    FOR UPDATE;
    PERFORM 1 FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
      AND o.folded_into_operation_id IN (inf.operation_id, pend.operation_id)
    ORDER BY o.operation_id
    FOR UPDATE;

    IF is_cfg AND inf.state = 'starting' AND NOT public.delivery_is_configuration_kind(inf.operation_kind) THEN
        -- The deploy has no revision yet: its render carries this change.
        PERFORM public.delivery_supersede_kind_in_set(p_tenant_id, p_environment_uid, inf.operation_id,
            p_operation_kind, p_operation_id);
        INSERT INTO public.delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
            correlation_id, state, request_digest, configuration, configuration_seq, folded_into_operation_id)
        VALUES (p_environment_uid, p_operation_id, p_tenant_id, p_operation_kind, NULLIF(p_correlation_id, ''),
            'pending', p_request_digest, config, seq, inf.operation_id);
    ELSIF is_cfg AND pend.operation_id IS NULL THEN
        INSERT INTO public.delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
            correlation_id, state, request_digest, configuration, configuration_seq)
        VALUES (p_environment_uid, p_operation_id, p_tenant_id, p_operation_kind, NULLIF(p_correlation_id, ''),
            'pending', p_request_digest, config, seq);
        UPDATE public.delivery_environments e SET pending_operation_id = p_operation_id
        WHERE e.environment_uid = p_environment_uid;
    ELSIF is_cfg AND pend.operation_kind = p_operation_kind THEN
        -- The set's carrier is of this kind: this change replaces it and carries the set.
        PERFORM public.delivery_supersede_kind_in_set(p_tenant_id, p_environment_uid, pend.operation_id,
            p_operation_kind, p_operation_id);
        UPDATE public.delivery_operations o SET folded_into_operation_id = p_operation_id
        WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
          AND o.folded_into_operation_id = pend.operation_id;
        INSERT INTO public.delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
            correlation_id, state, request_digest, configuration, configuration_seq)
        VALUES (p_environment_uid, p_operation_id, p_tenant_id, p_operation_kind, NULLIF(p_correlation_id, ''),
            'pending', p_request_digest, config, seq);
        UPDATE public.delivery_environments e SET pending_operation_id = p_operation_id
        WHERE e.environment_uid = p_environment_uid;
    ELSIF is_cfg THEN
        -- Into the pending deploy, or the pending set of changes of another kind.
        PERFORM public.delivery_supersede_kind_in_set(p_tenant_id, p_environment_uid, pend.operation_id,
            p_operation_kind, p_operation_id);
        INSERT INTO public.delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
            correlation_id, state, request_digest, configuration, configuration_seq, folded_into_operation_id)
        VALUES (p_environment_uid, p_operation_id, p_tenant_id, p_operation_kind, NULLIF(p_correlation_id, ''),
            'pending', p_request_digest, config, seq, pend.operation_id);
    ELSE
        IF pend.operation_id IS NOT NULL AND NOT public.delivery_is_configuration_kind(pend.operation_kind) THEN
            -- A newer deploy supersedes the pending one and takes its changes.
            UPDATE public.delivery_operations o SET folded_into_operation_id = p_operation_id
            WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
              AND o.folded_into_operation_id = pend.operation_id;
            PERFORM public.delivery_record_operation_end(p_tenant_id, p_environment_uid, pend.operation_id,
                'superseded', 'SUPERSEDED', '', p_operation_id, NULL);
        ELSIF pend.operation_id IS NOT NULL THEN
            -- It folds the pending set of changes whole.
            UPDATE public.delivery_operations o SET folded_into_operation_id = p_operation_id
            WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
              AND (o.folded_into_operation_id = pend.operation_id OR o.operation_id = pend.operation_id);
        END IF;
        INSERT INTO public.delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
            release_id, source_environment_uid, correlation_id, state, request_digest, pending_snapshot,
            snapshot_configuration_version)
        VALUES (p_environment_uid, p_operation_id, p_tenant_id, p_operation_kind, release,
            p_source_environment_uid, NULLIF(p_correlation_id, ''), 'pending', p_request_digest, p_snapshot,
            p_configuration_version);
        UPDATE public.delivery_environments e SET pending_operation_id = p_operation_id
        WHERE e.environment_uid = p_environment_uid;
    END IF;
    RETURN QUERY SELECT 'pending'::text, 'pending'::text, NULL::bigint,
        ARRAY(SELECT s.operation_id FROM public.delivery_operations s
              WHERE s.environment_uid = p_environment_uid AND s.superseded_by = p_operation_id
              ORDER BY s.finished_at, s.operation_id);
END
$$;

-- Name: delivery_required_components(bytea); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_required_components(p_snapshot bytea) RETURNS text[]
    LANGUAGE sql IMMUTABLE STRICT
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT COALESCE(array_agg(r->>'name' ORDER BY r->>'name'), ARRAY[]::TEXT[])
    FROM jsonb_array_elements(convert_from(p_snapshot, 'UTF8')::jsonb -> 'roots') e(r)
    WHERE r->>'unit' = 'component'
$$;

-- Name: delivery_revisions_after_deletion(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_revisions_after_deletion() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
BEGIN
    IF NEW.operation_kind <> 'delete'
       AND EXISTS (SELECT 1 FROM public.delivery_deletions d WHERE d.environment_uid = NEW.environment_uid) THEN
        RAISE EXCEPTION 'delivery environment % is being deleted: no revision after its deletion', NEW.environment_uid
            USING ERRCODE = 'LD040';
    END IF;
    RETURN NEW;
END
$$;

-- Name: delivery_revisions_operation_guard(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_revisions_operation_guard() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    op public.delivery_operations;
BEGIN
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = NEW.environment_uid AND o.operation_id = NEW.operation_id;
    IF NOT FOUND OR op.state = 'starting' THEN
        RETURN NEW;
    END IF;
    IF op.state = 'pending' AND op.pending_snapshot IS NOT NULL AND op.snapshot_configuration_version = (
        SELECT e.configuration_version FROM public.delivery_environments e WHERE e.environment_uid = NEW.environment_uid) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'operation % of environment % was recorded as an operation that is %, not a revision it may take now',
        NEW.operation_id, NEW.environment_uid, op.state USING ERRCODE = 'LD002';
END
$$;

-- Name: delivery_served_release(uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_served_release(p_environment_uid uuid) RETURNS text
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT CASE WHEN o.operation_kind = 'remove_app' THEN NULL ELSE o.release_id END
    FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.state = 'succeeded' AND o.release_id IS NOT NULL
    ORDER BY o.revision DESC LIMIT 1
$$;

-- Name: delivery_set_changes(uuid, uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_set_changes(p_environment_uid uuid, p_carrier uuid) RETURNS jsonb
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT COALESCE((SELECT a.rendered_configuration FROM public.delivery_operations a
                     JOIN public.delivery_environments e ON e.environment_uid = a.environment_uid
                     WHERE a.environment_uid = p_environment_uid AND a.revision = e.active_revision), '{}')
        || COALESCE((SELECT jsonb_object_agg(m.operation_kind, m.operation_id) FROM public.delivery_operations m
                     WHERE m.environment_uid = p_environment_uid AND m.state IN ('pending', 'starting')
                       AND (m.operation_id = p_carrier OR m.folded_into_operation_id = p_carrier)), '{}')
$$;

-- Name: delivery_settle_operation(text, uuid, uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_settle_operation(p_tenant_id text, p_environment_uid uuid, p_operation_id uuid) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    env public.delivery_environments;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_settle_operation');
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id) > 0 THEN
        RAISE EXCEPTION 'delivery_settle_operation takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    -- The environment's row first, as every function of the outbox locks it: a start of the
    -- same operation still uncommitted holds it, and the checks below read what it committed.
    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'operation % is not in flight in environment %', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD004';
    END IF;
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no operation settles until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;
    IF EXISTS (SELECT 1 FROM public.delivery_operations o
               WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id) THEN
        RAISE EXCEPTION 'operation % of environment % ends through delivery_finish_operation, not a settlement',
            p_operation_id, p_environment_uid USING ERRCODE = 'LD033';
    END IF;
    IF env.inflight_operation_id IS DISTINCT FROM p_operation_id THEN
        RAISE EXCEPTION 'operation % is not in flight in environment %', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD004';
    END IF;
    IF public.delivery_start_pending_operation(env.environment_uid) IS NULL THEN
        UPDATE public.delivery_environments e
        SET inflight_operation_id = NULL, inflight_operation_kind = NULL
        WHERE e.environment_uid = env.environment_uid;
    END IF;
END
$$;

-- Name: delivery_snapshot_paused(bytea); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_snapshot_paused(p_snapshot bytea) RETURNS boolean
    LANGUAGE sql IMMUTABLE STRICT
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT EXISTS (
        SELECT 1 FROM jsonb_array_elements(convert_from(p_snapshot, 'UTF8')::jsonb -> 'objects') e(o)
        WHERE o->'manifest'->>'kind' = 'ScaledObject'
          AND o->'manifest'->'metadata'->'annotations' ? 'autoscaling.keda.sh/paused-replicas')
$$;

-- Name: delivery_start_operation(uuid, uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_start_operation(p_environment_uid uuid, p_operation_id uuid) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    env public.delivery_environments;
    op  public.delivery_operations;
    rev public.delivery_revisions;
BEGIN
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid;
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id
    FOR UPDATE;
    UPDATE public.delivery_environments e SET pending_operation_id = NULL
    WHERE e.environment_uid = p_environment_uid;
    IF op.pending_snapshot IS NOT NULL AND op.snapshot_configuration_version = env.configuration_version THEN
        rev := public.delivery_append_revision(p_environment_uid, op.operation_id, op.operation_kind,
            op.request_digest, op.pending_snapshot);
        UPDATE public.delivery_operations o
        SET state = 'in_flight', revision = rev.revision, pending_snapshot = NULL,
            rendered_configuration = public.delivery_desired_changes(p_environment_uid)
        WHERE o.environment_uid = op.environment_uid AND o.operation_id = op.operation_id;
        RETURN;
    END IF;
    UPDATE public.delivery_environments e
    SET inflight_operation_id = op.operation_id, inflight_operation_kind = op.operation_kind
    WHERE e.environment_uid = p_environment_uid;
    UPDATE public.delivery_operations o
    SET state = 'starting', starting_at = clock_timestamp(), pending_snapshot = NULL
    WHERE o.environment_uid = op.environment_uid AND o.operation_id = op.operation_id;
END
$$;

-- Name: delivery_start_pending_operation(uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_start_pending_operation(p_environment_uid uuid) RETURNS uuid
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    next_op UUID;
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION 'a terminal transition runs under READ COMMITTED, not %: an older snapshot misses the operation that waits',
            current_setting('transaction_isolation') USING ERRCODE = 'LD035';
    END IF;
    SELECT o.operation_id INTO next_op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.state = 'pending' AND o.folded_into_operation_id IS NULL
    FOR UPDATE;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;
    PERFORM public.delivery_start_operation(p_environment_uid, next_op);
    RETURN next_op;
END
$$;

-- Name: delivery_status_versions(text, uuid[]); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_status_versions(p_cell_id text, p_environment_uids uuid[]) RETURNS bigint[]
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_status_versions');
    IF p_cell_id IS NULL OR p_environment_uids IS NULL OR array_position(p_environment_uids, NULL) IS NOT NULL THEN
        RAISE EXCEPTION 'delivery_status_versions takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF cardinality(p_environment_uids) > 1000 THEN
        RAISE EXCEPTION 'delivery_status_versions: % environments, above 1000', cardinality(p_environment_uids)
            USING ERRCODE = 'LD006';
    END IF;
    RETURN ARRAY(
        SELECT COALESCE(s.status_version, 0)
        FROM unnest(p_environment_uids) WITH ORDINALITY AS u(environment_uid, n)
        LEFT JOIN public.delivery_cell_states s
          ON s.cell_id = p_cell_id AND s.environment_uid = u.environment_uid
        ORDER BY u.n);
END
$$;

-- Name: delivery_step_release(text, text, text, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_step_release(p_release_id text, p_tenant_id text, p_from text, p_to text) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
BEGIN
    UPDATE public.releases r SET status = p_to
    WHERE r.id = p_release_id AND r.tenant_id = p_tenant_id AND r.status = p_from;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'release % of tenant % is not %, so it does not go to %', p_release_id, p_tenant_id,
            p_from, p_to;
    END IF;
END
$$;

-- Name: delivery_supersede_kind_in_set(text, uuid, uuid, text, uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_supersede_kind_in_set(p_tenant_id text, p_environment_uid uuid, p_carrier uuid, p_kind text, p_by uuid) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    m UUID;
BEGIN
    FOR m IN SELECT o.operation_id FROM public.delivery_operations o
             WHERE o.environment_uid = p_environment_uid AND o.state = 'pending' AND o.operation_kind = p_kind
               AND (o.folded_into_operation_id = p_carrier
                    OR (o.operation_id = p_carrier AND o.folded_into_operation_id IS NULL))
             ORDER BY o.operation_id
    LOOP
        PERFORM public.delivery_record_operation_end(p_tenant_id, p_environment_uid, m, 'superseded', 'SUPERSEDED', '',
            p_by, NULL);
    END LOOP;
END
$$;

-- Name: delivery_terminal_event_type(text, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_terminal_event_type(p_operation_kind text, p_transition text) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT CASE p_operation_kind
        WHEN 'promote' THEN 'deploy.'
        ELSE p_operation_kind || '.'
    END || p_transition
$$;

-- Name: delivery_worker_call_alone(text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.delivery_worker_call_alone(p_function text) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
BEGIN
    IF session_user = 'loop_runtime_worker' AND pg_current_xact_id_if_assigned() IS NOT NULL THEN
        RAISE EXCEPTION '% runs in a transaction of its own for the worker: this one already wrote or locked a row', p_function
            USING ERRCODE = 'LD007';
    END IF;
END
$$;

-- Name: metering_cost(bigint, interval); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.metering_cost(req_millicore bigint, dur interval) RETURNS bigint
    LANGUAGE sql IMMUTABLE PARALLEL SAFE
    AS $$ SELECT (req_millicore * EXTRACT(EPOCH FROM dur) / 1000)::bigint $$;

-- Name: metering_period_end(timestamp with time zone); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.metering_period_end(ts timestamp with time zone) RETURNS timestamp with time zone
    LANGUAGE sql IMMUTABLE PARALLEL SAFE
    AS $$ SELECT metering_period_start(ts) + interval '1 month' $$;

-- Name: metering_period_of(timestamp with time zone); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.metering_period_of(ts timestamp with time zone) RETURNS timestamp with time zone
    LANGUAGE sql IMMUTABLE PARALLEL SAFE
    AS $$ SELECT metering_period_start(ts) $$;

-- Name: metering_period_start(timestamp with time zone); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.metering_period_start(ts timestamp with time zone) RETURNS timestamp with time zone
    LANGUAGE sql IMMUTABLE PARALLEL SAFE
    AS $$ SELECT date_trunc('month', ts AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' $$;

-- Name: metering_split_head(timestamp with time zone, interval); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.metering_split_head(expected timestamp with time zone, max_delta interval) RETURNS interval
    LANGUAGE sql STABLE PARALLEL SAFE
    AS $$ SELECT GREATEST(LEAST(now(), expected + max_delta) - metering_period_end(expected), interval '0') $$;

-- Name: metering_split_tail(timestamp with time zone, interval); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.metering_split_tail(expected timestamp with time zone, max_delta interval) RETURNS interval
    LANGUAGE sql STABLE PARALLEL SAFE
    AS $$ SELECT GREATEST(LEAST(metering_period_end(expected), LEAST(now(), expected + max_delta)) - expected, interval '0') $$;

-- Name: platform_events_stamp_event_id(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.platform_events_stamp_event_id() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
BEGIN
    NEW.payload := NEW.payload || jsonb_build_object('event_id', NEW.id::text);
    RETURN NEW;
END;
$$;

-- Name: populate_cell_id_from_tenant(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.populate_cell_id_from_tenant() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.cell_id IS NULL THEN
        SELECT cell_id INTO NEW.cell_id FROM tenants WHERE id = NEW.tenant_id;
        IF NEW.cell_id IS NULL THEN
            RAISE EXCEPTION
                'cell_id not resolved for tenant % in table %: the tenant does not exist or has no cell',
                NEW.tenant_id, TG_TABLE_NAME;
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

-- Name: preview_environments_set_updated_at(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.preview_environments_set_updated_at() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    NEW.updated_at := now();
    RETURN NEW;
END;
$$;

-- Name: reject_attestation_url_mutation(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.reject_attestation_url_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF OLD.image_attestation_rekor_url IS NOT NULL
     AND NEW.image_attestation_rekor_url IS DISTINCT FROM OLD.image_attestation_rekor_url THEN
    RAISE EXCEPTION
      'image_attestation_rekor_url is write-once (release_id=%, old=%, new=%)',
      OLD.id, OLD.image_attestation_rekor_url, NEW.image_attestation_rekor_url
      USING ERRCODE = 'check_violation';
  END IF;
  RETURN NEW;
END;
$$;

-- Name: release_app_attestations_set_updated_at(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.release_app_attestations_set_updated_at() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    NEW.updated_at := now();
    RETURN NEW;
END;
$$;

-- Name: set_cells_updated_at(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.set_cells_updated_at() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    NEW.updated_at := now();
    RETURN NEW;
END;
$$;

-- Name: subscriptions_derive_delinquent_since(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.subscriptions_derive_delinquent_since() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    previous TIMESTAMPTZ;
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.delinquent_since IS NOT NULL THEN
            RAISE EXCEPTION 'subscriptions.delinquent_since is derived from status and cannot be written'
                USING ERRCODE = 'check_violation';
        END IF;
    ELSE
        IF NEW.delinquent_since IS DISTINCT FROM OLD.delinquent_since THEN
            RAISE EXCEPTION 'subscriptions.delinquent_since is derived from status and cannot be written'
                USING ERRCODE = 'check_violation';
        END IF;
        previous := OLD.delinquent_since;
    END IF;
    IF NEW.status IN ('past_due', 'unpaid') THEN
        NEW.delinquent_since := COALESCE(previous, now());
    ELSE
        NEW.delinquent_since := NULL;
    END IF;
    RETURN NEW;
END
$$;

-- Name: subscriptions_notify_standing(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.subscriptions_notify_standing() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    -- On INSERT, OLD is NULL, so every column is distinct and the new row notifies.
    IF OLD.status IS DISTINCT FROM NEW.status OR OLD.plan IS DISTINCT FROM NEW.plan THEN
        PERFORM pg_notify('loop_runtime_billing_standing', NEW.account_id);
    END IF;
    RETURN NULL;
END
$$;

-- Name: workflow_capacity_check(text, integer, uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_capacity_check(p_tenant_id text, p_max_open integer, p_workflow_id uuid) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    open_count INTEGER;
BEGIN
    PERFORM public.workflow_request_lock('workflow-capacity/' || p_tenant_id);
    SELECT count(DISTINCT r.workflow_id) INTO open_count FROM public.workflow_runs r
    WHERE r.tenant_id = p_tenant_id AND r.reservation_released_at IS NULL
      AND r.workflow_id IS DISTINCT FROM p_workflow_id;
    IF open_count >= p_max_open THEN
        RAISE EXCEPTION 'tenant % holds % open workflows, its plan allows %', p_tenant_id, open_count, p_max_open
            USING ERRCODE = 'LW008';
    END IF;
END
$$;

-- Name: workflow_clock(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_clock() RETURNS timestamp with time zone
    LANGUAGE sql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT clock_timestamp()
$$;

-- Name: workflow_clock_slot(integer); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_clock_slot(p_slot_ms integer) RETURNS bigint
    LANGUAGE sql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT floor(extract(epoch FROM public.workflow_clock()) * 1000 / p_slot_ms)::BIGINT
$$;

-- Name: workflow_immutable_guard(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_immutable_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    -- Each table's fields are read only under its own name: PL/pgSQL resolves a field of OLD
    -- when it plans the expression, whatever the other operands are.
    IF TG_OP = 'UPDATE' THEN
        IF TG_TABLE_NAME = 'workflow_run_pods' THEN
            IF OLD.state = 'admitted' AND NEW.state <> 'admitted'
               AND (to_jsonb(NEW) - 'state' - 'ended_at') = (to_jsonb(OLD) - 'state' - 'ended_at') THEN
                RETURN NEW;
            END IF;
        ELSIF TG_TABLE_NAME = 'workflow_run_intents' THEN
            IF OLD.state = 'open' AND NEW.state <> 'open'
               AND (to_jsonb(NEW) - 'state' - 'resolved_at') = (to_jsonb(OLD) - 'state' - 'resolved_at') THEN
                RETURN NEW;
            END IF;
        ELSIF TG_TABLE_NAME = 'workflow_run_outputs' THEN
            IF OLD.collected_at IS NULL AND NEW.collected_at IS NOT NULL
               -- intact is generated, and NEW holds no generated value before the row is written.
               AND (to_jsonb(NEW) - 'collected_at' - 'intact') = (to_jsonb(OLD) - 'collected_at' - 'intact') THEN
                RETURN NEW;
            END IF;
        END IF;
    END IF;
    RAISE EXCEPTION '% rows never change but along their protocol', TG_TABLE_NAME USING ERRCODE = 'check_violation';
END
$$;

-- Name: workflow_request_isolation_check(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_request_isolation_check() RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION 'workflow requests run in READ COMMITTED, not in %', current_setting('transaction_isolation')
            USING ERRCODE = 'LW006';
    END IF;
END
$$;

-- Name: workflow_request_lock(text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_request_lock(p_key text) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    SET lock_timeout TO '2s'
    AS $$
BEGIN
    BEGIN
        PERFORM pg_advisory_xact_lock(hashtextextended(p_key, 0));
    EXCEPTION WHEN lock_not_available THEN
        RAISE EXCEPTION 'another request holds %; try again', p_key USING ERRCODE = 'LW009';
    END;
END
$$;

-- Name: workflow_runs; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.workflow_runs (
    run_id uuid DEFAULT gen_random_uuid() NOT NULL,
    tenant_id text NOT NULL,
    workflow_id uuid NOT NULL,
    stage integer NOT NULL,
    attempt integer NOT NULL,
    previous_run_id uuid,
    input_output_id uuid,
    environment_uid uuid NOT NULL,
    component text NOT NULL,
    operation_id uuid,
    request_digest text,
    cell_id text NOT NULL,
    placement_epoch bigint NOT NULL,
    state text DEFAULT 'Pending'::text NOT NULL,
    unknown_reason text,
    failure_reason text,
    cell_generation smallint DEFAULT 1 NOT NULL,
    cell_acked_generation smallint DEFAULT 0 NOT NULL,
    reported_generation smallint DEFAULT 0 NOT NULL,
    workflow_run_uid text,
    job_uid text,
    job_condition text DEFAULT 'none'::text NOT NULL,
    job_gone boolean DEFAULT false NOT NULL,
    run_gone boolean DEFAULT false NOT NULL,
    condition_lost boolean DEFAULT false NOT NULL,
    name_empty boolean DEFAULT false NOT NULL,
    deadline_started_slot bigint,
    deadline_evaluated_slot bigint,
    deadline_prev_pair boolean DEFAULT false NOT NULL,
    deadline_credit integer DEFAULT 0 NOT NULL,
    deadline_expired boolean DEFAULT false NOT NULL,
    winner_output_id uuid,
    reserved_cpu_millis bigint NOT NULL,
    reserved_memory_bytes bigint NOT NULL,
    reservation_released_at timestamp with time zone,
    cancel_requested_at timestamp with time zone,
    terminal_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT workflow_runs_attempt_check CHECK ((attempt >= 1)),
    CONSTRAINT workflow_runs_bound CHECK (((state <> ALL (ARRAY['Running'::text, 'AwaitingOutput'::text, 'Succeeded'::text])) OR (job_uid IS NOT NULL))),
    CONSTRAINT workflow_runs_cell_generation_check CHECK ((cell_generation = ANY (ARRAY[1, 2]))),
    CONSTRAINT workflow_runs_check CHECK (((cell_acked_generation >= 0) AND (cell_acked_generation <= cell_generation))),
    CONSTRAINT workflow_runs_check1 CHECK (((reported_generation >= 0) AND (reported_generation <= cell_acked_generation))),
    CONSTRAINT workflow_runs_condition_lost CHECK (((NOT condition_lost) OR (job_gone AND (job_condition = 'none'::text)))),
    CONSTRAINT workflow_runs_deadline_credit_check CHECK ((deadline_credit >= 0)),
    CONSTRAINT workflow_runs_deadline_expired CHECK (((NOT deadline_expired) OR (deadline_started_slot IS NOT NULL))),
    CONSTRAINT workflow_runs_deadline_slots CHECK (((deadline_started_slot IS NULL) = (deadline_evaluated_slot IS NULL))),
    CONSTRAINT workflow_runs_deadline_started CHECK (((state <> 'AwaitingOutput'::text) OR (deadline_started_slot IS NOT NULL))),
    CONSTRAINT workflow_runs_failure CHECK (((state = 'Failed'::text) = (failure_reason IS NOT NULL))),
    CONSTRAINT workflow_runs_failure_reason_check CHECK ((failure_reason = ANY (ARRAY['JobFailed'::text, 'OutputDeadline'::text, 'Resolved'::text]))),
    CONSTRAINT workflow_runs_first_or_retry CHECK (((attempt = 1) = (previous_run_id IS NULL))),
    CONSTRAINT workflow_runs_input CHECK (((stage = 1) = (input_output_id IS NULL))),
    CONSTRAINT workflow_runs_job_condition_check CHECK ((job_condition = ANY (ARRAY['none'::text, 'complete'::text, 'failed'::text]))),
    CONSTRAINT workflow_runs_job_uid_check CHECK (((octet_length(job_uid) >= 1) AND (octet_length(job_uid) <= 128))),
    CONSTRAINT workflow_runs_name_empty_after_stop CHECK (((NOT name_empty) OR (cell_acked_generation = 2))),
    CONSTRAINT workflow_runs_operation_id_check CHECK ((operation_id <> '00000000-0000-0000-0000-000000000000'::uuid)),
    CONSTRAINT workflow_runs_placement_epoch_check CHECK ((placement_epoch >= 1)),
    CONSTRAINT workflow_runs_released_when_terminal CHECK (((reservation_released_at IS NULL) OR (terminal_at IS NOT NULL))),
    CONSTRAINT workflow_runs_request_digest_check CHECK ((request_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT workflow_runs_request_pair CHECK (((operation_id IS NULL) = (request_digest IS NULL))),
    CONSTRAINT workflow_runs_reserved_cpu_millis_check CHECK ((reserved_cpu_millis >= 0)),
    CONSTRAINT workflow_runs_reserved_memory_bytes_check CHECK ((reserved_memory_bytes >= 0)),
    CONSTRAINT workflow_runs_run_id_check CHECK ((run_id <> '00000000-0000-0000-0000-000000000000'::uuid)),
    CONSTRAINT workflow_runs_state_check CHECK ((state = ANY (ARRAY['Pending'::text, 'Running'::text, 'AwaitingOutput'::text, 'Cancelling'::text, 'Unknown'::text, 'Succeeded'::text, 'Failed'::text, 'Cancelled'::text]))),
    CONSTRAINT workflow_runs_stop CHECK (((state <> ALL (ARRAY['Cancelling'::text, 'Unknown'::text, 'Succeeded'::text, 'Failed'::text, 'Cancelled'::text])) OR (cell_generation = 2))),
    CONSTRAINT workflow_runs_terminal CHECK (((state = ANY (ARRAY['Succeeded'::text, 'Failed'::text, 'Cancelled'::text])) = (terminal_at IS NOT NULL))),
    CONSTRAINT workflow_runs_unknown CHECK (((state = 'Unknown'::text) = (unknown_reason IS NOT NULL))),
    CONSTRAINT workflow_runs_unknown_reason_check CHECK ((unknown_reason = ANY (ARRAY['JobLost'::text, 'RunLost'::text, 'EvidenceLost'::text]))),
    CONSTRAINT workflow_runs_winner CHECK (((state = 'Succeeded'::text) = (winner_output_id IS NOT NULL))),
    CONSTRAINT workflow_runs_workflow_run_uid_check CHECK (((octet_length(workflow_run_uid) >= 1) AND (octet_length(workflow_run_uid) <= 128)))
);

ALTER TABLE ONLY public.workflow_runs FORCE ROW LEVEL SECURITY;

-- Name: workflow_request_recorded(uuid, uuid, text, text, text, uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_request_recorded(p_environment_uid uuid, p_operation_id uuid, p_component text, p_kind text, p_digest text, p_previous_run_id uuid) RETURNS public.workflow_runs
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    wf public.workflows;
    run public.workflow_runs;
BEGIN
    SELECT * INTO wf FROM public.workflows w
    WHERE w.environment_uid = p_environment_uid AND w.operation_id = p_operation_id AND w.component = p_component;
    IF FOUND THEN
        IF p_kind <> 'start' OR wf.request_digest IS DISTINCT FROM p_digest THEN
            RAISE EXCEPTION 'operation % of environment % started workflow % with another request',
                p_operation_id, p_environment_uid, wf.workflow_id USING ERRCODE = 'LW002';
        END IF;
        SELECT * INTO run FROM public.workflow_runs r
        WHERE r.workflow_id = wf.workflow_id AND r.stage = 1 AND r.attempt = 1;
        RETURN run;
    END IF;
    -- Between the two reads, a shared advisory lock until the end of the transaction: nothing
    -- holds it exclusively but the test that puts a start between them
    -- (TestAStartCommittedBetweenTheTwoReadsOfARequestIsAReplay), where its request waits.
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('workflow-request-between-reads', 0));
    SELECT * INTO run FROM public.workflow_runs r
    WHERE r.environment_uid = p_environment_uid AND r.operation_id = p_operation_id AND r.component = p_component
      AND r.previous_run_id IS NOT NULL;
    IF FOUND THEN
        IF p_kind <> 'retry' OR run.request_digest IS DISTINCT FROM p_digest
           OR run.previous_run_id IS DISTINCT FROM p_previous_run_id THEN
            RAISE EXCEPTION 'operation % of environment % started run % with another request',
                p_operation_id, p_environment_uid, run.run_id USING ERRCODE = 'LW002';
        END IF;
        RETURN run;
    END IF;
    RETURN NULL;
END
$$;

-- Name: workflow_results_probe(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_results_probe() RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_results_probe');
    INSERT INTO public.workflow_results_probes (probed_at) VALUES (public.workflow_clock()) ON CONFLICT DO NOTHING;
    DELETE FROM public.workflow_results_probes p WHERE p.probed_at < public.workflow_clock() - interval '1 day';
END
$$;

-- Name: workflow_retry(text, uuid, uuid, text, integer); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_retry(p_tenant_id text, p_previous_run_id uuid, p_operation_id uuid, p_request_digest text, p_max_open integer) RETURNS TABLE(replayed boolean, workflow_id uuid, run_id uuid)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    SET lock_timeout TO '2s'
    AS $_$
#variable_conflict use_column
DECLARE
    prev public.workflow_runs;
    prior public.workflow_runs;
    stg public.workflow_stages;
    env public.delivery_environments;
    new_run UUID;
BEGIN
    IF num_nulls(p_tenant_id, p_previous_run_id, p_operation_id, p_request_digest, p_max_open) > 0 THEN
        RAISE EXCEPTION 'workflow_retry takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    PERFORM public.workflow_request_isolation_check();
    IF p_max_open < 0 OR p_request_digest !~ '^[0-9a-f]{64}$' THEN
        RAISE EXCEPTION 'workflow_retry takes a hex digest and no negative limit' USING ERRCODE = 'LW006';
    END IF;
    SELECT * INTO prev FROM public.workflow_runs r WHERE r.run_id = p_previous_run_id;
    IF NOT FOUND OR prev.tenant_id IS DISTINCT FROM p_tenant_id THEN
        RAISE EXCEPTION 'workflow run % is not in scope', p_previous_run_id USING ERRCODE = 'LW003';
    END IF;

    prior := public.workflow_request_recorded(prev.environment_uid, p_operation_id, prev.component, 'retry',
        p_request_digest, prev.run_id);
    IF prior.run_id IS NOT NULL THEN
        RETURN QUERY SELECT true, prior.workflow_id, prior.run_id;
        RETURN;
    END IF;
    -- The row locks come before the lock of the request's identity, so a request never holds
    -- its identity while it waits on a row; the function's lock_timeout bounds each wait.
    -- FOR SHARE, not FOR KEY SHARE: a move of the placement updates the row, and the retry
    -- waits for it to commit and reads the placement it left. The environment comes first, as
    -- in the delivery functions that lock it and then cancel the runs in it.
    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = prev.environment_uid AND e.deleted_at IS NULL
    FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not live in tenant %', prev.environment_uid, p_tenant_id
            USING ERRCODE = 'LW001';
    END IF;
    prev := public.workflow_run_lock(p_previous_run_id, NULL);
    PERFORM public.workflow_request_lock('workflow-request/' || prev.environment_uid::text || '/'
        || p_operation_id::text || '/' || prev.component);
    -- ReplayRecheck: a concurrent request with the same identity may have inserted between
    -- the first read and the lock.
    prior := public.workflow_request_recorded(prev.environment_uid, p_operation_id, prev.component, 'retry',
        p_request_digest, prev.run_id);
    IF prior.run_id IS NOT NULL THEN
        RETURN QUERY SELECT true, prior.workflow_id, prior.run_id;
        RETURN;
    END IF;

    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no run is retried until recovery ends', prev.environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;
    IF prev.state NOT IN ('Failed', 'Cancelled') OR prev.reservation_released_at IS NULL
       OR EXISTS (SELECT 1 FROM public.workflow_runs r
                  WHERE r.workflow_id = prev.workflow_id AND r.stage = prev.stage AND r.attempt > prev.attempt) THEN
        RAISE EXCEPTION 'run % is %, still holds its capacity, or was retried already', prev.run_id, prev.state
            USING ERRCODE = 'LW007';
    END IF;
    IF (env.cell_id, env.placement_epoch) IS DISTINCT FROM (prev.cell_id, prev.placement_epoch) THEN
        RAISE EXCEPTION 'environment % moved from cell % epoch % to cell % epoch % since run %',
            prev.environment_uid, prev.cell_id, prev.placement_epoch, env.cell_id, env.placement_epoch, prev.run_id
            USING ERRCODE = 'LW010';
    END IF;
    -- A later stage's retry adds a run to a workflow that may still hold capacity through an
    -- earlier stage; it does not open another one.
    PERFORM public.workflow_capacity_check(p_tenant_id, p_max_open, prev.workflow_id);

    SELECT * INTO stg FROM public.workflow_stages s WHERE s.workflow_id = prev.workflow_id AND s.stage = prev.stage;
    INSERT INTO public.workflow_runs (tenant_id, workflow_id, stage, attempt, previous_run_id, input_output_id,
        environment_uid, component, operation_id, request_digest, cell_id, placement_epoch,
        reserved_cpu_millis, reserved_memory_bytes)
    VALUES (p_tenant_id, prev.workflow_id, prev.stage, prev.attempt + 1, prev.run_id, prev.input_output_id,
        prev.environment_uid, prev.component, p_operation_id, p_request_digest, prev.cell_id, prev.placement_epoch,
        stg.cpu_millis, stg.memory_bytes)
    RETURNING workflow_runs.run_id INTO new_run;

    RETURN QUERY SELECT false, prev.workflow_id, new_run;
END
$_$;

-- Name: workflow_run_admit(uuid, text, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_admit(p_run_id uuid, p_job_uid text, p_pod_uid text) RETURNS boolean
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    run public.workflow_runs;
    known public.workflow_run_pods;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_admit');
    IF num_nulls(p_run_id, p_job_uid, p_pod_uid) > 0
       OR octet_length(p_job_uid) NOT BETWEEN 1 AND 128 OR octet_length(p_pod_uid) NOT BETWEEN 1 AND 128 THEN
        RAISE EXCEPTION 'workflow_run_admit takes a run, a Job UID and a pod UID of 1 to 128 bytes'
            USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, NULL);
    SELECT * INTO known FROM public.workflow_run_pods p WHERE p.run_id = p_run_id AND p.pod_uid = p_pod_uid;
    IF FOUND AND (known.state <> 'admitted' OR known.job_uid <> p_job_uid) THEN
        RETURN false;
    END IF;
    IF run.state = 'Pending' AND NOT run.run_gone THEN
        UPDATE public.workflow_runs r SET job_uid = p_job_uid, state = 'Running', updated_at = clock_timestamp()
        WHERE r.run_id = p_run_id RETURNING * INTO run;
    ELSIF NOT (run.state = 'Running' AND run.job_uid = p_job_uid) THEN
        RETURN false;
    END IF;
    INSERT INTO public.workflow_run_pods (run_id, pod_uid, tenant_id, job_uid)
    VALUES (p_run_id, p_pod_uid, run.tenant_id, p_job_uid)
    ON CONFLICT DO NOTHING;
    RETURN true;
END
$$;

-- Name: workflow_run_cancel(text, uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_cancel(p_tenant_id text, p_run_id uuid) RETURNS public.workflow_runs
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    run public.workflow_runs;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_cancel');
    IF num_nulls(p_tenant_id, p_run_id) > 0 THEN
        RAISE EXCEPTION 'workflow_run_cancel takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, NULL);
    IF run.tenant_id IS DISTINCT FROM p_tenant_id THEN
        RAISE EXCEPTION 'workflow run % is not in scope', p_run_id USING ERRCODE = 'LW003';
    END IF;
    IF run.state IN ('Pending', 'Running', 'AwaitingOutput', 'Unknown') THEN
        UPDATE public.workflow_runs r
        SET state = 'Cancelling', unknown_reason = NULL, cell_generation = 2,
            cancel_requested_at = clock_timestamp(), updated_at = clock_timestamp()
        WHERE r.run_id = p_run_id;
    END IF;
    -- A run the cell already reported stopped ends at once: no report may come to decide it.
    RETURN public.workflow_run_decide(p_run_id);
END
$$;

-- Name: workflow_run_cell_ack(text, uuid, smallint, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_cell_ack(p_cell_id text, p_run_id uuid, p_generation smallint, p_workflow_run_uid text) RETURNS public.workflow_runs
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    run public.workflow_runs;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_cell_ack');
    IF num_nulls(p_cell_id, p_run_id, p_generation) > 0 THEN
        RAISE EXCEPTION 'workflow_run_cell_ack takes no NULL argument but the WorkflowRun UID'
            USING ERRCODE = 'LW006';
    END IF;
    IF (p_generation = 1 AND p_workflow_run_uid IS NULL)
       OR (p_workflow_run_uid IS NOT NULL AND octet_length(p_workflow_run_uid) NOT BETWEEN 1 AND 128) THEN
        RAISE EXCEPTION 'a WorkflowRun UID is 1 to 128 bytes, and the create carries one' USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, p_cell_id);
    IF p_generation < 1 OR p_generation > run.cell_generation THEN
        RAISE EXCEPTION 'workflow run % asks for generation %, not %', p_run_id, run.cell_generation, p_generation
            USING ERRCODE = 'LW006';
    END IF;
    IF p_workflow_run_uid IS NOT NULL AND run.workflow_run_uid IS NOT NULL
       AND run.workflow_run_uid <> p_workflow_run_uid THEN
        RAISE EXCEPTION 'workflow run % is bound to WorkflowRun %, not %', p_run_id, run.workflow_run_uid,
            p_workflow_run_uid USING ERRCODE = 'LW004';
    END IF;
    UPDATE public.workflow_runs r
    SET workflow_run_uid = coalesce(r.workflow_run_uid, p_workflow_run_uid),
        cell_acked_generation = greatest(r.cell_acked_generation, p_generation),
        updated_at = clock_timestamp()
    WHERE r.run_id = p_run_id;
    RETURN public.workflow_run_decide(p_run_id);
END
$$;

-- Name: workflow_run_cell_due(text, integer); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_cell_due(p_cell_id text, p_batch integer) RETURNS TABLE(run_id uuid, tenant_id text, workflow_id uuid, stage integer, attempt integer, environment_uid uuid, component text, cell_generation smallint, active_deadline_seconds integer, deadline_slot_ms integer, snapshot bytea, snapshot_digest text, input_object_key text, input_object_version text, input_digest text)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
#variable_conflict use_column
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_cell_due');
    IF num_nulls(p_cell_id, p_batch) > 0 OR p_batch NOT BETWEEN 1 AND 1000 THEN
        RAISE EXCEPTION 'workflow_run_cell_due takes a cell and a batch of 1 to 1000' USING ERRCODE = 'LW006';
    END IF;
    RETURN QUERY
    SELECT r.run_id, r.tenant_id, r.workflow_id, r.stage, r.attempt, r.environment_uid, r.component,
        r.cell_generation, s.active_deadline_seconds, w.deadline_slot_ms, s.snapshot, s.snapshot_digest,
        o.object_key, o.object_version, o.digest
    FROM public.workflow_runs r
    JOIN public.workflows w ON w.workflow_id = r.workflow_id
    JOIN public.workflow_stages s ON s.workflow_id = r.workflow_id AND s.stage = r.stage
    LEFT JOIN public.workflow_run_outputs o ON o.output_id = r.input_output_id
    WHERE r.cell_id = p_cell_id AND r.cell_acked_generation < r.cell_generation
    ORDER BY r.created_at, r.run_id
    LIMIT p_batch;
END
$$;

-- Name: workflow_run_cell_report(text, uuid, smallint, uuid, bigint, text, text, text, text, text, boolean, text[], text[], text[]); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_cell_report(p_cell_id text, p_run_id uuid, p_generation smallint, p_report_id uuid, p_stamp_slot bigint, p_workflow_run_uid text, p_persisted_job_uid text, p_job_at_name text, p_job_condition text, p_condition_of text, p_condition_lost boolean, p_pod_uids text[], p_pod_jobs text[], p_pod_outcomes text[]) RETURNS text
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    run public.workflow_runs;
    wf public.workflows;
    known public.workflow_run_pods;
    i INTEGER;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_cell_report');
    IF num_nulls(p_cell_id, p_run_id, p_generation, p_report_id, p_stamp_slot, p_job_condition, p_condition_lost,
                 p_pod_uids, p_pod_jobs, p_pod_outcomes) > 0 THEN
        RAISE EXCEPTION 'workflow_run_cell_report takes no NULL argument but the UIDs' USING ERRCODE = 'LW006';
    END IF;
    IF p_generation NOT IN (1, 2) OR p_job_condition NOT IN ('none', 'complete', 'failed')
       OR (p_job_condition <> 'none') <> (p_condition_of IS NOT NULL)
       OR (p_condition_lost AND p_job_condition <> 'none')
       OR cardinality(p_pod_uids) IS DISTINCT FROM cardinality(p_pod_outcomes)
       OR cardinality(p_pod_uids) IS DISTINCT FROM cardinality(p_pod_jobs)
       OR array_position(p_pod_uids, NULL) IS NOT NULL OR array_position(p_pod_jobs, NULL) IS NOT NULL
       OR array_position(p_pod_outcomes, NULL) IS NOT NULL
       OR EXISTS (SELECT 1 FROM unnest(p_pod_outcomes) o WHERE o NOT IN ('succeeded', 'failed', 'lost'))
       OR EXISTS (SELECT 1 FROM unnest(p_pod_uids || p_pod_jobs) u WHERE octet_length(u) NOT BETWEEN 1 AND 128)
       OR EXISTS (SELECT 1 FROM unnest(ARRAY[p_workflow_run_uid, p_persisted_job_uid, p_job_at_name, p_condition_of]) u
                  WHERE u IS NOT NULL AND octet_length(u) NOT BETWEEN 1 AND 128) THEN
        RAISE EXCEPTION 'workflow_run_cell_report: a malformed report of run %', p_run_id USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, p_cell_id);
    IF p_generation > run.cell_generation THEN
        RAISE EXCEPTION 'workflow run % has no generation % yet', p_run_id, p_generation USING ERRCODE = 'LW006';
    END IF;
    IF p_generation > run.cell_acked_generation THEN
        RETURN 'ahead';
    END IF;
    IF p_generation < run.reported_generation THEN
        RETURN 'stale';
    END IF;
    IF p_workflow_run_uid IS NOT NULL AND run.workflow_run_uid IS NOT NULL
       AND run.workflow_run_uid <> p_workflow_run_uid THEN
        RAISE EXCEPTION 'workflow run % is bound to WorkflowRun %, the report came from %', p_run_id,
            run.workflow_run_uid, p_workflow_run_uid USING ERRCODE = 'LW004';
    END IF;

    -- Bind: only a run Pending binds the Job its WorkflowRun persisted; a run in Cancelling
    -- binds none, and what decides it is the cell's stop.
    IF p_persisted_job_uid IS NOT NULL AND run.job_uid IS NOT NULL AND run.job_uid <> p_persisted_job_uid THEN
        RAISE EXCEPTION 'workflow run % is bound to Job %, its WorkflowRun persisted %', p_run_id, run.job_uid,
            p_persisted_job_uid USING ERRCODE = 'LW004';
    END IF;
    IF p_persisted_job_uid IS NOT NULL AND run.job_uid IS NULL AND run.state = 'Pending' THEN
        UPDATE public.workflow_runs r SET job_uid = p_persisted_job_uid, state = 'Running'
        WHERE r.run_id = p_run_id RETURNING * INTO run;
    END IF;

    IF p_job_condition <> 'none' AND run.job_uid IS NOT NULL THEN
        IF p_condition_of <> run.job_uid THEN
            RAISE EXCEPTION 'workflow run % is bound to Job %, the condition is of %', p_run_id, run.job_uid,
                p_condition_of USING ERRCODE = 'LW004';
        END IF;
        IF run.job_condition <> 'none' AND run.job_condition <> p_job_condition THEN
            RAISE EXCEPTION 'Job % of run % was %, the report says %', run.job_uid, p_run_id, run.job_condition,
                p_job_condition USING ERRCODE = 'LW004';
        END IF;
    END IF;
    IF p_condition_lost AND p_persisted_job_uid IS NOT NULL AND p_job_at_name IS NOT DISTINCT FROM p_persisted_job_uid THEN
        RAISE EXCEPTION 'workflow run %: the report shows the Job it says is lost at the run''s name', p_run_id
            USING ERRCODE = 'LW006';
    END IF;
    UPDATE public.workflow_runs r
    SET run_gone = r.run_gone OR p_workflow_run_uid IS NULL,
        -- GoneNeedsAdopted: only a report made once the WorkflowRun persisted the bound Job, or
        -- was deleted, shows the bound Job gone; one made before says nothing of it.
        job_gone = r.job_gone OR (r.job_uid IS NOT NULL AND p_job_at_name IS DISTINCT FROM r.job_uid
                                  AND (p_persisted_job_uid IS NOT DISTINCT FROM r.job_uid
                                       OR p_workflow_run_uid IS NULL)),
        -- LostIsFinal: a condition that arrives once its loss was recorded is ignored.
        job_condition = CASE WHEN r.job_uid IS NOT NULL AND r.job_condition = 'none' AND NOT r.condition_lost
                             THEN p_job_condition ELSE r.job_condition END,
        -- The loss of the bound Job's condition counts from a report that shows that Job gone,
        -- and only while no condition was read: a condition read before stays the source.
        condition_lost = r.condition_lost
            OR (p_condition_lost AND r.job_uid IS NOT NULL AND r.job_condition = 'none'
                AND p_job_at_name IS DISTINCT FROM r.job_uid
                AND (p_persisted_job_uid IS NOT DISTINCT FROM r.job_uid OR p_workflow_run_uid IS NULL)),
        -- EmptyNeedsStop: only a report made after the stop counts, and the latest one decides.
        name_empty = CASE WHEN p_generation = 2 THEN p_job_at_name IS NULL ELSE r.name_empty END,
        reported_generation = p_generation,
        updated_at = clock_timestamp()
    WHERE r.run_id = p_run_id;

    FOR i IN 1 .. cardinality(p_pod_uids) LOOP
        SELECT * INTO known FROM public.workflow_run_pods p WHERE p.run_id = p_run_id AND p.pod_uid = p_pod_uids[i];
        CONTINUE WHEN NOT FOUND;
        IF known.job_uid <> p_pod_jobs[i] OR (known.state <> 'admitted' AND known.state <> p_pod_outcomes[i]) THEN
            RAISE EXCEPTION 'pod % of run % was % of Job %, the report says % of Job %', p_pod_uids[i], p_run_id,
                known.state, known.job_uid, p_pod_outcomes[i], p_pod_jobs[i] USING ERRCODE = 'LW004';
        END IF;
        IF known.state = 'admitted' THEN
            UPDATE public.workflow_run_pods p SET state = p_pod_outcomes[i], ended_at = clock_timestamp()
            WHERE p.run_id = p_run_id AND p.pod_uid = p_pod_uids[i];
        END IF;
    END LOOP;

    run := public.workflow_run_decide(p_run_id);
    -- The deadline counts slots in which reports of the cell arrived (RunDeadline.tla), while
    -- it has not run out. Once it ran out, or the run left AwaitingOutput, nothing reads the
    -- arrivals again: they go, with the reports they used. Every run ends with the cell's
    -- report of the stop, so none outlives it.
    IF run.state = 'AwaitingOutput' AND NOT run.deadline_expired THEN
        SELECT * INTO wf FROM public.workflows w WHERE w.workflow_id = run.workflow_id;
        INSERT INTO public.workflow_run_report_arrivals (run_id, report_id, stamp_slot, arrived_slot)
        VALUES (p_run_id, p_report_id, p_stamp_slot, public.workflow_clock_slot(wf.deadline_slot_ms))
        ON CONFLICT DO NOTHING;
    ELSE
        DELETE FROM public.workflow_run_report_arrivals a WHERE a.run_id = p_run_id;
        DELETE FROM public.workflow_run_reports_used u WHERE u.run_id = p_run_id;
    END IF;
    RETURN 'accepted';
END
$$;

-- Name: workflow_run_collect_output(uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_collect_output(p_output_id uuid) RETURNS boolean
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    o public.workflow_run_outputs;
    run public.workflow_runs;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_collect_output');
    IF p_output_id IS NULL THEN
        RAISE EXCEPTION 'workflow_run_collect_output takes an output' USING ERRCODE = 'LW006';
    END IF;
    SELECT * INTO o FROM public.workflow_run_outputs x WHERE x.output_id = p_output_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'output % is not in scope', p_output_id USING ERRCODE = 'LW003';
    END IF;
    run := public.workflow_run_lock(o.run_id, NULL);
    -- Read again under the run's lock: a concurrent collection may have marked it since.
    SELECT * INTO o FROM public.workflow_run_outputs x WHERE x.output_id = p_output_id;
    IF o.collected_at IS NOT NULL THEN
        RETURN true;
    END IF;
    IF run.terminal_at IS NULL OR run.winner_output_id IS NOT DISTINCT FROM p_output_id
       OR EXISTS (SELECT 1 FROM public.workflow_runs r WHERE r.input_output_id = p_output_id) THEN
        RETURN false;
    END IF;
    UPDATE public.workflow_run_outputs x SET collected_at = clock_timestamp() WHERE x.output_id = p_output_id;
    RETURN true;
END
$$;

-- Name: workflow_run_decide(uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_decide(p_run_id uuid) RETURNS public.workflow_runs
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    run public.workflow_runs;
    wf public.workflows;
    stg public.workflow_stages;
    first_output UUID;
    first_succeeded BOOLEAN;
BEGIN
    SELECT * INTO run FROM public.workflow_runs r WHERE r.run_id = p_run_id FOR NO KEY UPDATE;
    SELECT * INTO wf FROM public.workflows w WHERE w.workflow_id = run.workflow_id;

    IF run.job_condition = 'none'
       AND ((run.state = 'Running' AND run.job_gone) OR (run.state IN ('Pending', 'Running') AND run.run_gone)) THEN
        UPDATE public.workflow_runs r
        SET state = 'Unknown', unknown_reason = CASE WHEN r.job_gone THEN 'JobLost' ELSE 'RunLost' END,
            cell_generation = 2, updated_at = clock_timestamp()
        WHERE r.run_id = p_run_id RETURNING * INTO run;
    END IF;

    IF (run.state = 'Running' OR (run.state = 'Unknown' AND NOT run.deadline_expired))
       AND run.job_condition = 'complete' THEN
        UPDATE public.workflow_runs r
        SET state = 'AwaitingOutput', unknown_reason = NULL,
            deadline_started_slot = public.workflow_clock_slot(wf.deadline_slot_ms),
            deadline_evaluated_slot = public.workflow_clock_slot(wf.deadline_slot_ms) - 1,
            deadline_prev_pair = false, updated_at = clock_timestamp()
        WHERE r.run_id = p_run_id RETURNING * INTO run;
    END IF;

    IF run.state IN ('AwaitingOutput', 'Unknown') AND run.job_condition = 'complete' THEN
        SELECT c.output_id, c.producer_succeeded INTO first_output, first_succeeded
        FROM public.workflow_run_first_contender(run) c;
        IF first_output IS NOT NULL AND first_succeeded THEN
            run := public.workflow_run_end(p_run_id, 'Succeeded', NULL, first_output);
            IF run.stage < wf.stage_count THEN
                SELECT * INTO stg FROM public.workflow_stages s
                WHERE s.workflow_id = run.workflow_id AND s.stage = run.stage + 1;
                INSERT INTO public.workflow_runs (tenant_id, workflow_id, stage, attempt, input_output_id,
                    environment_uid, component, cell_id, placement_epoch, reserved_cpu_millis, reserved_memory_bytes)
                VALUES (run.tenant_id, run.workflow_id, stg.stage, 1, first_output,
                    run.environment_uid, stg.component, run.cell_id, run.placement_epoch, stg.cpu_millis,
                    stg.memory_bytes);
            END IF;
        END IF;
    END IF;

    IF run.state IN ('Running', 'Unknown') AND run.job_condition = 'failed' THEN
        run := public.workflow_run_end(p_run_id, 'Failed', 'JobFailed', NULL);
    END IF;

    IF run.state = 'AwaitingOutput' AND run.deadline_expired
       AND NOT public.workflow_run_has_eligible(run)
       AND NOT EXISTS (SELECT 1 FROM public.workflow_run_intents i WHERE i.run_id = p_run_id AND i.state = 'open')
       AND NOT EXISTS (SELECT 1 FROM public.workflow_run_intents i
                       JOIN public.workflow_run_pods p ON p.run_id = i.run_id AND p.pod_uid = i.pod_uid
                       WHERE i.run_id = p_run_id AND p.state = 'admitted') THEN
        IF EXISTS (SELECT 1 FROM public.workflow_run_intents i
                   JOIN public.workflow_run_pods p ON p.run_id = i.run_id AND p.pod_uid = i.pod_uid
                   WHERE i.run_id = p_run_id AND p.state = 'lost') THEN
            UPDATE public.workflow_runs r
            SET state = 'Unknown', unknown_reason = 'EvidenceLost', cell_generation = 2,
                updated_at = clock_timestamp()
            WHERE r.run_id = p_run_id RETURNING * INTO run;
        ELSIF NOT EXISTS (SELECT 1 FROM public.workflow_run_intents i
                          JOIN public.workflow_run_pods p ON p.run_id = i.run_id AND p.pod_uid = i.pod_uid
                          WHERE i.run_id = p_run_id AND p.state NOT IN ('succeeded', 'failed')) THEN
            run := public.workflow_run_end(p_run_id, 'Failed', 'OutputDeadline', NULL);
        END IF;
    END IF;

    IF run.state = 'Cancelling' AND public.workflow_run_stopped(run) THEN
        run := public.workflow_run_end(p_run_id, 'Cancelled', NULL, NULL);
    END IF;

    -- The reservation goes back once the cell reported the stop (ReleaseNeedsStop), with no
    -- Job at the run's name (ReleaseNeedsNoJob) and the outcome of every pod the gate admitted
    -- (ReleaseNeedsOutcomes), each checked here apart from the cancel's.
    IF run.terminal_at IS NOT NULL AND run.reservation_released_at IS NULL
       AND run.cell_acked_generation = 2 AND run.name_empty
       AND NOT EXISTS (SELECT 1 FROM public.workflow_run_pods p WHERE p.run_id = p_run_id AND p.state = 'admitted') THEN
        UPDATE public.workflow_runs r SET reservation_released_at = clock_timestamp(), updated_at = clock_timestamp()
        WHERE r.run_id = p_run_id RETURNING * INTO run;
    END IF;
    RETURN run;
END
$$;

-- Name: workflow_run_end(uuid, text, text, uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_end(p_run_id uuid, p_state text, p_reason text, p_winner uuid) RETURNS public.workflow_runs
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    run public.workflow_runs;
    mode TEXT;
BEGIN
    -- No run ends while its environment recovers from a restore (LD020): the facts that
    -- decided it may be replaced. The caller retries, and the run ends once the
    -- environment serves again. workflow_run_lock holds the environment's row.
    SELECT e.recovery_mode INTO mode FROM public.workflow_runs r
    JOIN public.delivery_environments e ON e.environment_uid = r.environment_uid
    WHERE r.run_id = p_run_id;
    IF FOUND AND mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment of run % is in %: no run ends until recovery ends', p_run_id, mode
            USING ERRCODE = 'LD020';
    END IF;
    UPDATE public.workflow_runs r
    SET state = p_state, failure_reason = p_reason, unknown_reason = NULL, winner_output_id = p_winner,
        cell_generation = 2, terminal_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE r.run_id = p_run_id RETURNING * INTO run;
    PERFORM public.workflow_run_event(run, lower(p_state));
    RETURN run;
END
$$;

-- Name: workflow_run_event(public.workflow_runs, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_event(run public.workflow_runs, p_transition text) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    env public.delivery_environments;
BEGIN
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = run.environment_uid;
    INSERT INTO public.platform_events (idempotency_key, source, event_type, tenant_id, payload)
    VALUES ('run/' || run.run_id::text || '/' || p_transition, 'loop-runtime-api', 'run.' || p_transition,
        run.tenant_id, jsonb_build_object(
            'run_id', run.run_id, 'workflow_id', run.workflow_id, 'stage', run.stage, 'attempt', run.attempt,
            'component', run.component, 'project', env.project_id, 'environment', env.environment,
            'state', run.state, 'reason', coalesce(run.failure_reason, '')));
END
$$;

-- Name: workflow_run_first_contender(public.workflow_runs); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_first_contender(run public.workflow_runs, OUT output_id uuid, OUT producer_succeeded boolean) RETURNS record
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT o.output_id, p.state = 'succeeded'
    FROM public.workflow_run_outputs o
    JOIN public.workflow_run_pods p ON p.run_id = o.run_id AND p.pod_uid = o.pod_uid
    WHERE o.run_id = run.run_id AND o.intact
      AND o.job_uid = run.job_uid AND p.job_uid = run.job_uid
      AND p.state IN ('admitted', 'succeeded')
    ORDER BY o.record_seq
    LIMIT 1
$$;

-- Name: workflow_run_grant_upload(uuid, text, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_grant_upload(p_run_id uuid, p_job_uid text, p_pod_uid text) RETURNS boolean
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    run public.workflow_runs;
    known public.workflow_run_intents;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_grant_upload');
    IF num_nulls(p_run_id, p_job_uid, p_pod_uid) > 0 THEN
        RAISE EXCEPTION 'workflow_run_grant_upload takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, NULL);
    IF run.state NOT IN ('Running', 'AwaitingOutput')
       OR NOT EXISTS (SELECT 1 FROM public.workflow_run_pods p
                      WHERE p.run_id = p_run_id AND p.pod_uid = p_pod_uid AND p.job_uid = p_job_uid
                        AND p.state = 'admitted') THEN
        RETURN false;
    END IF;
    SELECT * INTO known FROM public.workflow_run_intents i WHERE i.run_id = p_run_id AND i.pod_uid = p_pod_uid;
    IF FOUND THEN
        RETURN known.state = 'open';
    END IF;
    INSERT INTO public.workflow_run_intents (run_id, pod_uid, tenant_id) VALUES (p_run_id, p_pod_uid, run.tenant_id);
    RETURN true;
END
$$;

-- Name: workflow_run_has_eligible(public.workflow_runs); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_has_eligible(run public.workflow_runs) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT EXISTS (
        SELECT 1 FROM public.workflow_run_outputs o
        JOIN public.workflow_run_pods p ON p.run_id = o.run_id AND p.pod_uid = o.pod_uid
        WHERE o.run_id = run.run_id AND o.intact
          AND o.job_uid = run.job_uid AND p.job_uid = run.job_uid AND p.state = 'succeeded')
$$;

-- Name: workflow_run_key_of_no_use(public.workflow_runs); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_key_of_no_use(run public.workflow_runs) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT run.deadline_expired
        OR run.state IN ('Cancelling', 'Succeeded', 'Failed', 'Cancelled')
        OR (run.state = 'Unknown' AND run.job_condition = 'none' AND run.condition_lost)
$$;

-- Name: workflow_run_lock(uuid, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_lock(p_run_id uuid, p_cell_id text) RETURNS public.workflow_runs
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    wf_id UUID;
    env_uid UUID;
    run public.workflow_runs;
BEGIN
    SELECT r.workflow_id, r.environment_uid INTO wf_id, env_uid FROM public.workflow_runs r WHERE r.run_id = p_run_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'workflow run % is not in scope', p_run_id USING ERRCODE = 'LW003';
    END IF;
    -- The environment's row before the run's, as the delivery functions that lock it and
    -- then cancel its runs, and FOR KEY SHARE, which a restore's EXCLUSIVE lock on the
    -- environments waits for: a decision either commits before a restore or reads the
    -- recovery mode it left (workflow_run_end).
    PERFORM 1 FROM public.delivery_environments e WHERE e.environment_uid = env_uid FOR KEY SHARE;
    PERFORM 1 FROM public.workflows w WHERE w.workflow_id = wf_id FOR NO KEY UPDATE;
    SELECT * INTO run FROM public.workflow_runs r WHERE r.run_id = p_run_id FOR NO KEY UPDATE;
    IF p_cell_id IS NOT NULL AND run.cell_id IS DISTINCT FROM p_cell_id THEN
        RAISE EXCEPTION 'workflow run % is not in cell %', p_run_id, p_cell_id USING ERRCODE = 'LW003';
    END IF;
    RETURN run;
END
$$;

-- Name: workflow_run_may_seal(uuid, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_may_seal(p_run_id uuid, p_pod_uid text) RETURNS boolean
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    run public.workflow_runs;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_may_seal');
    IF num_nulls(p_run_id, p_pod_uid) > 0 THEN
        RAISE EXCEPTION 'workflow_run_may_seal takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, NULL);
    RETURN public.workflow_run_seal_allowed(run, p_pod_uid);
END
$$;

-- Name: workflow_run_record_output(uuid, text, text, text, text, bigint, text, bigint, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_record_output(p_run_id uuid, p_job_uid text, p_pod_uid text, p_object_key text, p_object_version text, p_size_bytes bigint, p_digest text, p_declared_size bigint, p_declared_digest text) RETURNS uuid
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    run public.workflow_runs;
    o public.workflow_run_outputs;
    intent_state TEXT;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_record_output');
    IF num_nulls(p_run_id, p_job_uid, p_pod_uid, p_object_key, p_object_version, p_size_bytes, p_digest,
                 p_declared_size, p_declared_digest) > 0 THEN
        RAISE EXCEPTION 'workflow_run_record_output takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, NULL);
    SELECT * INTO o FROM public.workflow_run_outputs x
    WHERE (x.run_id = p_run_id AND x.pod_uid = p_pod_uid) OR x.object_key = p_object_key;
    IF FOUND THEN
        IF (o.run_id, o.job_uid, o.pod_uid, o.object_key, o.object_version, o.size_bytes, o.digest,
            o.declared_size, o.declared_digest)
           IS DISTINCT FROM
           (p_run_id, p_job_uid, p_pod_uid, p_object_key, p_object_version, p_size_bytes, p_digest,
            p_declared_size, p_declared_digest) THEN
            RAISE EXCEPTION 'pod % of run % recorded another output', p_pod_uid, p_run_id USING ERRCODE = 'LW004';
        END IF;
        RETURN o.output_id;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM public.workflow_run_pods p
                   WHERE p.run_id = p_run_id AND p.pod_uid = p_pod_uid AND p.job_uid = p_job_uid) THEN
        RAISE EXCEPTION 'pod % of Job % was not admitted to run %', p_pod_uid, p_job_uid, p_run_id
            USING ERRCODE = 'LW004';
    END IF;
    SELECT i.state INTO intent_state FROM public.workflow_run_intents i
    WHERE i.run_id = p_run_id AND i.pod_uid = p_pod_uid;
    IF intent_state IS DISTINCT FROM 'open' THEN
        RAISE EXCEPTION 'pod % of run % holds no open upload intent', p_pod_uid, p_run_id USING ERRCODE = 'LW005';
    END IF;
    INSERT INTO public.workflow_run_outputs (run_id, tenant_id, job_uid, pod_uid, object_key, object_version,
        size_bytes, digest, declared_size, declared_digest)
    VALUES (p_run_id, run.tenant_id, p_job_uid, p_pod_uid, p_object_key, p_object_version, p_size_bytes,
        p_digest, p_declared_size, p_declared_digest)
    RETURNING * INTO o;
    UPDATE public.workflow_run_intents i SET state = 'recorded', resolved_at = clock_timestamp()
    WHERE i.run_id = p_run_id AND i.pod_uid = p_pod_uid;
    PERFORM public.workflow_run_decide(p_run_id);
    RETURN o.output_id;
END
$$;

-- Name: workflow_run_resolve(text, uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_resolve(p_tenant_id text, p_run_id uuid) RETURNS public.workflow_runs
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    run public.workflow_runs;
BEGIN
    IF num_nulls(p_tenant_id, p_run_id) > 0 THEN
        RAISE EXCEPTION 'workflow_run_resolve takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, NULL);
    IF run.tenant_id IS DISTINCT FROM p_tenant_id THEN
        RAISE EXCEPTION 'workflow run % is not in scope', p_run_id USING ERRCODE = 'LW003';
    END IF;
    IF run.state = 'Failed' AND run.failure_reason = 'Resolved' THEN
        RETURN run;
    END IF;
    IF run.state <> 'Unknown'
       OR EXISTS (SELECT 1 FROM public.workflow_run_pods p WHERE p.run_id = p_run_id AND p.state = 'admitted')
       OR EXISTS (SELECT 1 FROM public.workflow_run_intents i WHERE i.run_id = p_run_id AND i.state = 'open')
       OR (run.job_condition = 'complete' AND public.workflow_run_has_eligible(run))
       OR (run.job_condition = 'none' AND run.job_uid IS NOT NULL AND NOT run.condition_lost) THEN
        RAISE EXCEPTION 'workflow run % is % and may still prove a success', p_run_id, run.state USING ERRCODE = 'LW005';
    END IF;
    run := public.workflow_run_end(p_run_id, 'Failed', 'Resolved', NULL);
    RETURN public.workflow_run_decide(p_run_id);
END
$$;

-- Name: workflow_run_seal(uuid, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_seal(p_run_id uuid, p_pod_uid text) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    run public.workflow_runs;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_seal');
    IF num_nulls(p_run_id, p_pod_uid) > 0 THEN
        RAISE EXCEPTION 'workflow_run_seal takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, NULL);
    IF EXISTS (SELECT 1 FROM public.workflow_run_intents i
               WHERE i.run_id = p_run_id AND i.pod_uid = p_pod_uid AND i.state = 'sealed') THEN
        RETURN;
    END IF;
    IF NOT public.workflow_run_seal_allowed(run, p_pod_uid) THEN
        RAISE EXCEPTION 'the key of pod % of run % may not be sealed', p_pod_uid, p_run_id USING ERRCODE = 'LW005';
    END IF;
    UPDATE public.workflow_run_intents i SET state = 'sealed', resolved_at = clock_timestamp()
    WHERE i.run_id = p_run_id AND i.pod_uid = p_pod_uid;
    PERFORM public.workflow_run_decide(p_run_id);
END
$$;

-- Name: workflow_run_seal_allowed(public.workflow_runs, text); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_seal_allowed(run public.workflow_runs, p_pod_uid text) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT EXISTS (
        SELECT 1 FROM public.workflow_run_intents i
        JOIN public.workflow_run_pods p ON p.run_id = i.run_id AND p.pod_uid = i.pod_uid
        WHERE i.run_id = run.run_id AND i.pod_uid = p_pod_uid AND i.state = 'open'
          AND p.state IN ('succeeded', 'failed', 'lost')
          AND (p.state <> 'succeeded' OR public.workflow_run_key_of_no_use(run)))
$$;

-- Name: workflow_run_stopped(public.workflow_runs); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_stopped(run public.workflow_runs) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT run.cell_acked_generation = 2 AND run.name_empty
       AND NOT EXISTS (SELECT 1 FROM public.workflow_run_pods p WHERE p.run_id = run.run_id AND p.state = 'admitted')
$$;

-- Name: workflow_run_tick_deadline(uuid); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_run_tick_deadline(p_run_id uuid) RETURNS public.workflow_runs
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    run public.workflow_runs;
    wf public.workflows;
    x BIGINT;
    prev_pair BOOLEAN;
    fresh_reports UUID[];
    probed BOOLEAN;
    pair BOOLEAN;
    counts BOOLEAN;
    expired BOOLEAN;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_tick_deadline');
    IF p_run_id IS NULL THEN
        RAISE EXCEPTION 'workflow_run_tick_deadline takes a run' USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, NULL);
    IF run.state <> 'AwaitingOutput' OR run.deadline_expired THEN
        RETURN public.workflow_run_decide(p_run_id);
    END IF;
    SELECT * INTO wf FROM public.workflows w WHERE w.workflow_id = run.workflow_id;
    x := public.workflow_clock_slot(wf.deadline_slot_ms) - 1;
    IF x <= run.deadline_evaluated_slot THEN
        RETURN run;
    END IF;
    prev_pair := run.deadline_prev_pair AND x = run.deadline_evaluated_slot + 1;
    SELECT coalesce(array_agg(DISTINCT a.report_id), '{}') INTO fresh_reports
    FROM public.workflow_run_report_arrivals a
    WHERE a.run_id = p_run_id AND a.arrived_slot = x
      AND a.stamp_slot + 1 >= x AND a.stamp_slot <= x
      AND NOT EXISTS (SELECT 1 FROM public.workflow_run_reports_used u
                      WHERE u.run_id = p_run_id AND u.report_id = a.report_id)
      -- OneReportPerSlot: a report stamped like one already used is taken for it.
      AND NOT EXISTS (SELECT 1 FROM public.workflow_run_reports_used u
                      WHERE u.run_id = p_run_id AND u.stamp_slot = a.stamp_slot);
    probed := EXISTS (SELECT 1 FROM public.workflow_results_probes p
                      WHERE p.probed_at >= to_timestamp(x * wf.deadline_slot_ms / 1000.0)
                        AND p.probed_at < to_timestamp((x + 1) * wf.deadline_slot_ms / 1000.0));
    pair := cardinality(fresh_reports) > 0 AND probed;
    counts := pair AND prev_pair;
    INSERT INTO public.workflow_run_reports_used (run_id, report_id, stamp_slot, used_in_slot)
    SELECT p_run_id, a.report_id, max(a.stamp_slot), x FROM public.workflow_run_report_arrivals a
    WHERE a.run_id = p_run_id AND a.arrived_slot = x AND a.report_id = ANY (fresh_reports)
    GROUP BY a.report_id
    ON CONFLICT DO NOTHING;
    UPDATE public.workflow_runs r
    SET deadline_evaluated_slot = x, deadline_prev_pair = pair,
        deadline_credit = r.deadline_credit + CASE WHEN counts THEN 1 ELSE 0 END,
        deadline_expired = r.deadline_credit + CASE WHEN counts THEN 1 ELSE 0 END >= wf.output_deadline_slots,
        updated_at = clock_timestamp()
    WHERE r.run_id = p_run_id;
    -- Once the deadline ran out no slot is evaluated again, and its rows all go.
    expired := run.deadline_credit + CASE WHEN counts THEN 1 ELSE 0 END >= wf.output_deadline_slots;
    DELETE FROM public.workflow_run_report_arrivals a WHERE a.run_id = p_run_id AND (a.arrived_slot <= x OR expired);
    DELETE FROM public.workflow_run_reports_used u WHERE u.run_id = p_run_id AND (u.stamp_slot + 1 < x OR expired);
    RETURN public.workflow_run_decide(p_run_id);
END
$$;

-- Name: workflow_runs_guard(); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_runs_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF (NEW.run_id, NEW.tenant_id, NEW.workflow_id, NEW.stage, NEW.attempt, NEW.previous_run_id,
        NEW.input_output_id, NEW.environment_uid, NEW.component, NEW.operation_id, NEW.request_digest,
        NEW.cell_id, NEW.placement_epoch, NEW.reserved_cpu_millis, NEW.reserved_memory_bytes)
       IS DISTINCT FROM
       (OLD.run_id, OLD.tenant_id, OLD.workflow_id, OLD.stage, OLD.attempt, OLD.previous_run_id,
        OLD.input_output_id, OLD.environment_uid, OLD.component, OLD.operation_id, OLD.request_digest,
        OLD.cell_id, OLD.placement_epoch, OLD.reserved_cpu_millis, OLD.reserved_memory_bytes) THEN
        RAISE EXCEPTION 'workflow run % keeps its identity', OLD.run_id USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.state IS DISTINCT FROM OLD.state AND NOT (OLD.state, NEW.state) IN (
        ('Pending', 'Running'), ('Pending', 'Cancelling'), ('Pending', 'Unknown'),
        ('Running', 'AwaitingOutput'), ('Running', 'Unknown'), ('Running', 'Failed'), ('Running', 'Cancelling'),
        ('AwaitingOutput', 'Succeeded'), ('AwaitingOutput', 'Failed'), ('AwaitingOutput', 'Unknown'),
        ('AwaitingOutput', 'Cancelling'),
        ('Unknown', 'AwaitingOutput'), ('Unknown', 'Succeeded'), ('Unknown', 'Failed'), ('Unknown', 'Cancelling'),
        ('Cancelling', 'Cancelled')) THEN
        RAISE EXCEPTION 'workflow run % cannot go from % to %', OLD.run_id, OLD.state, NEW.state
            USING ERRCODE = 'check_violation';
    END IF;
    IF (OLD.job_uid IS NOT NULL AND NEW.job_uid IS DISTINCT FROM OLD.job_uid)
       OR (OLD.workflow_run_uid IS NOT NULL AND NEW.workflow_run_uid IS DISTINCT FROM OLD.workflow_run_uid)
       OR (OLD.job_condition <> 'none' AND NEW.job_condition IS DISTINCT FROM OLD.job_condition)
       OR (OLD.job_gone AND NOT NEW.job_gone)
       OR (OLD.run_gone AND NOT NEW.run_gone)
       OR (OLD.condition_lost AND NOT NEW.condition_lost)
       OR (OLD.deadline_expired AND NOT NEW.deadline_expired)
       OR (OLD.winner_output_id IS NOT NULL AND NEW.winner_output_id IS DISTINCT FROM OLD.winner_output_id)
       OR (OLD.reservation_released_at IS NOT NULL
           AND NEW.reservation_released_at IS DISTINCT FROM OLD.reservation_released_at)
       OR (OLD.deadline_started_slot IS NOT NULL
           AND NEW.deadline_started_slot IS DISTINCT FROM OLD.deadline_started_slot)
       OR NEW.deadline_credit < OLD.deadline_credit
       OR NEW.deadline_evaluated_slot < OLD.deadline_evaluated_slot
       OR NEW.cell_generation < OLD.cell_generation
       OR NEW.cell_acked_generation < OLD.cell_acked_generation
       OR NEW.reported_generation < OLD.reported_generation THEN
        RAISE EXCEPTION 'workflow run % changed a fact that never turns back', OLD.run_id
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;

-- Name: workflow_start(text, uuid, uuid, text, bigint, text[], integer[], bigint[], bigint[], bytea[], integer, integer, integer, integer); Type: FUNCTION; Schema: public; Owner: -

CREATE FUNCTION public.workflow_start(p_tenant_id text, p_environment_uid uuid, p_operation_id uuid, p_request_digest text, p_revision bigint, p_components text[], p_active_deadlines integer[], p_cpu_millis bigint[], p_memory_bytes bigint[], p_snapshots bytea[], p_output_deadline_slots integer, p_deadline_slot_ms integer, p_output_retention_seconds integer, p_max_open integer) RETURNS TABLE(replayed boolean, workflow_id uuid, run_id uuid)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    SET lock_timeout TO '2s'
    AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;
    wf public.workflows;
    prior public.workflow_runs;
    n INTEGER;
    new_run UUID;
BEGIN
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id, p_request_digest, p_revision, p_components,
                 p_active_deadlines, p_cpu_millis, p_memory_bytes, p_snapshots, p_output_deadline_slots,
                 p_deadline_slot_ms, p_output_retention_seconds, p_max_open) > 0 THEN
        RAISE EXCEPTION 'workflow_start takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    PERFORM public.workflow_request_isolation_check();
    n := coalesce(cardinality(p_components), 0);
    IF n < 1 OR n > 16
       OR cardinality(p_active_deadlines) IS DISTINCT FROM n OR cardinality(p_snapshots) IS DISTINCT FROM n
       OR cardinality(p_cpu_millis) IS DISTINCT FROM n OR cardinality(p_memory_bytes) IS DISTINCT FROM n
       OR array_position(p_components, NULL) IS NOT NULL OR array_position(p_snapshots, NULL) IS NOT NULL
       OR array_position(p_active_deadlines, NULL) IS NOT NULL OR array_position(p_cpu_millis, NULL) IS NOT NULL
       OR array_position(p_memory_bytes, NULL) IS NOT NULL THEN
        RAISE EXCEPTION 'a workflow has 1 to 16 stages, each with a component, a deadline, a capacity and a snapshot'
            USING ERRCODE = 'LW006';
    END IF;
    IF p_output_deadline_slots <= 0 OR p_deadline_slot_ms NOT BETWEEN 1000 AND 3600000
       OR p_output_retention_seconds <= 0 OR p_max_open < 0 THEN
        RAISE EXCEPTION 'a workflow needs a positive output deadline and retention' USING ERRCODE = 'LW006';
    END IF;

    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = p_environment_uid AND e.deleted_at IS NULL
    FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not live in tenant %', p_environment_uid, p_tenant_id
            USING ERRCODE = 'LW001';
    END IF;

    prior := public.workflow_request_recorded(p_environment_uid, p_operation_id, p_components[1], 'start',
        p_request_digest, NULL);
    IF prior.run_id IS NOT NULL THEN
        RETURN QUERY SELECT true, prior.workflow_id, prior.run_id;
        RETURN;
    END IF;
    PERFORM public.workflow_request_lock('workflow-request/' || p_environment_uid::text || '/' || p_operation_id::text
        || '/' || p_components[1]);
    -- ReplayRecheck: a concurrent request with the same identity may have inserted between
    -- the first read and the lock.
    prior := public.workflow_request_recorded(p_environment_uid, p_operation_id, p_components[1], 'start',
        p_request_digest, NULL);
    IF prior.run_id IS NOT NULL THEN
        RETURN QUERY SELECT true, prior.workflow_id, prior.run_id;
        RETURN;
    END IF;
    -- A replay answers what was recorded; a new run waits for the environment to serve again.
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no run starts until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;
    PERFORM public.workflow_capacity_check(p_tenant_id, p_max_open, NULL);

    INSERT INTO public.workflows (tenant_id, environment_uid, operation_id, component, request_digest, revision,
        cell_id, placement_epoch, stage_count, output_deadline_slots, deadline_slot_ms, output_retention_seconds)
    VALUES (p_tenant_id, p_environment_uid, p_operation_id, p_components[1], p_request_digest, p_revision, env.cell_id,
        env.placement_epoch, n, p_output_deadline_slots, p_deadline_slot_ms, p_output_retention_seconds)
    RETURNING * INTO wf;

    INSERT INTO public.workflow_stages (workflow_id, stage, tenant_id, component, active_deadline_seconds,
        cpu_millis, memory_bytes, snapshot, snapshot_digest)
    SELECT wf.workflow_id, s.i, p_tenant_id, p_components[s.i], p_active_deadlines[s.i], p_cpu_millis[s.i],
        p_memory_bytes[s.i], p_snapshots[s.i], encode(sha256(p_snapshots[s.i]), 'hex')
    FROM generate_series(1, n) AS s(i);

    INSERT INTO public.workflow_runs (tenant_id, workflow_id, stage, attempt, environment_uid, component,
        operation_id, request_digest, cell_id, placement_epoch, reserved_cpu_millis, reserved_memory_bytes)
    VALUES (p_tenant_id, wf.workflow_id, 1, 1, p_environment_uid, p_components[1], p_operation_id,
        p_request_digest, env.cell_id, env.placement_epoch, p_cpu_millis[1], p_memory_bytes[1])
    RETURNING workflow_runs.run_id INTO new_run;

    RETURN QUERY SELECT false, wf.workflow_id, new_run;
END
$$;

-- Name: account_limit_overrides; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.account_limit_overrides (
    account_id text NOT NULL,
    metric text NOT NULL,
    hard_limit integer NOT NULL,
    reason text NOT NULL,
    source text NOT NULL,
    granted_by text NOT NULL,
    granted_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone,
    CONSTRAINT account_limit_overrides_check CHECK (((expires_at IS NULL) OR (expires_at > granted_at))),
    CONSTRAINT account_limit_overrides_granted_by_check CHECK (((length(btrim(granted_by)) >= 1) AND (length(btrim(granted_by)) <= 200))),
    CONSTRAINT account_limit_overrides_hard_limit_check CHECK ((hard_limit > 0)),
    CONSTRAINT account_limit_overrides_metric_check CHECK ((metric = ANY (ARRAY['tenants'::text, 'projects'::text, 'environments'::text, 'seats'::text]))),
    CONSTRAINT account_limit_overrides_reason_check CHECK (((length(btrim(reason)) >= 1) AND (length(btrim(reason)) <= 500))),
    CONSTRAINT account_limit_overrides_source_check CHECK ((source ~ '^(operator|wave:[a-z0-9][a-z0-9-]{0,62})$'::text))
);

-- Name: account_members; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.account_members (
    account_id text NOT NULL,
    user_id text NOT NULL,
    role text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT account_members_role_check CHECK ((role = ANY (ARRAY['owner'::text, 'admin'::text, 'member'::text])))
);

-- Name: accounts; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.accounts (
    id text NOT NULL,
    display_name text NOT NULL,
    plan text DEFAULT 'starter'::text NOT NULL,
    owner_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

-- Name: app_scaling_config; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.app_scaling_config (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    tenant_id text NOT NULL,
    project_id text NOT NULL,
    environment text NOT NULL,
    app_name text NOT NULL,
    min_replicas integer NOT NULL,
    max_replicas integer NOT NULL,
    target_cpu_pct integer,
    scale_to_zero boolean DEFAULT false NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_by text DEFAULT ''::text NOT NULL,
    config_hash text DEFAULT ''::text NOT NULL,
    target_memory_pct integer,
    CONSTRAINT app_scaling_config_check CHECK ((max_replicas >= min_replicas)),
    CONSTRAINT app_scaling_config_environment_syntax_check CHECK ((environment ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'::text)),
    CONSTRAINT app_scaling_config_min_replicas_check CHECK ((min_replicas >= 0)),
    CONSTRAINT app_scaling_config_target_cpu_pct_check CHECK (((target_cpu_pct IS NULL) OR ((target_cpu_pct >= 1) AND (target_cpu_pct <= 100)))),
    CONSTRAINT app_scaling_config_target_memory_pct_check CHECK (((target_memory_pct IS NULL) OR ((target_memory_pct >= 1) AND (target_memory_pct <= 100)))),
    CONSTRAINT chk_scale_to_zero_requires_min_zero CHECK (((NOT scale_to_zero) OR (min_replicas = 0)))
);

ALTER TABLE ONLY public.app_scaling_config FORCE ROW LEVEL SECURITY;

-- Name: artifact_invites; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.artifact_invites (
    artifact_id text NOT NULL,
    tenant_id text NOT NULL,
    email text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT artifact_invites_email_check CHECK (((email = lower(email)) AND (email ~~ '%_@_%'::text)))
);

ALTER TABLE ONLY public.artifact_invites FORCE ROW LEVEL SECURITY;

-- Name: artifacts; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.artifacts (
    id text NOT NULL,
    tenant_id text NOT NULL,
    author_id text NOT NULL,
    author_email text DEFAULT ''::text NOT NULL,
    title text NOT NULL,
    visibility text DEFAULT 'private'::text NOT NULL,
    version integer NOT NULL,
    size_bytes bigint NOT NULL,
    file_count integer NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT artifacts_file_count_check CHECK (((file_count >= 1) AND (file_count <= 500))),
    CONSTRAINT artifacts_id_check CHECK ((id ~ '^art-[0-9a-f]{16}$'::text)),
    CONSTRAINT artifacts_size_bytes_check CHECK (((size_bytes >= 0) AND (size_bytes <= 16777216))),
    CONSTRAINT artifacts_title_check CHECK (((char_length(title) >= 1) AND (char_length(title) <= 200))),
    CONSTRAINT artifacts_version_check CHECK ((version >= 1)),
    CONSTRAINT artifacts_visibility_check CHECK ((visibility = ANY (ARRAY['private'::text, 'invited'::text, 'public'::text])))
);

ALTER TABLE ONLY public.artifacts FORCE ROW LEVEL SECURITY;

-- Name: audit_log; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.audit_log (
    id integer NOT NULL,
    tenant_id text NOT NULL,
    action text NOT NULL,
    actor text NOT NULL,
    resource_type text NOT NULL,
    resource_id text NOT NULL,
    correlation_id text,
    metadata jsonb,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

ALTER TABLE ONLY public.audit_log FORCE ROW LEVEL SECURITY;

-- Name: audit_log_id_seq; Type: SEQUENCE; Schema: public; Owner: -

CREATE SEQUENCE public.audit_log_id_seq
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

-- Name: audit_log_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -

ALTER SEQUENCE public.audit_log_id_seq OWNED BY public.audit_log.id;

-- Name: builds; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.builds (
    id text NOT NULL,
    tenant_id text NOT NULL,
    project_id text NOT NULL,
    environment text NOT NULL,
    status text NOT NULL,
    correlation_id text NOT NULL,
    created_by text NOT NULL,
    commit_sha text,
    apps_spec jsonb,
    workflow_id text,
    error_message text,
    duration_seconds integer,
    cell_id text NOT NULL,
    processing_by text,
    processing_since timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    started_at timestamp with time zone,
    finished_at timestamp with time zone,
    bundle_digest text,
    project_ref text,
    source_digest text,
    source_size bigint,
    CONSTRAINT builds_source_digest_check CHECK ((source_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT builds_source_identity_whole CHECK (((source_digest IS NULL) = (source_size IS NULL))),
    CONSTRAINT builds_source_size_check CHECK ((source_size > 0)),
    CONSTRAINT builds_status_check CHECK ((status = ANY (ARRAY['QUEUED'::text, 'RUNNING'::text, 'RELEASING'::text, 'SUCCEEDED'::text, 'FAILED'::text, 'CANCELLING'::text, 'CANCELLED'::text])))
);

ALTER TABLE ONLY public.builds FORCE ROW LEVEL SECURITY;

-- Name: cells; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.cells (
    cell_id text NOT NULL,
    display_name text NOT NULL,
    status text DEFAULT 'active'::text NOT NULL,
    region text DEFAULT 'unknown'::text NOT NULL,
    capacity_tenants_max integer,
    notes text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT cells_capacity_tenants_max_check CHECK (((capacity_tenants_max IS NULL) OR (capacity_tenants_max >= 0))),
    CONSTRAINT cells_cell_id_check CHECK ((cell_id ~ '^cell-[a-z0-9-]+$'::text)),
    CONSTRAINT cells_status_check CHECK ((status = ANY (ARRAY['active'::text, 'draining'::text, 'maintenance'::text, 'retired'::text])))
);

-- Name: circuit_breakers; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.circuit_breakers (
    key text NOT NULL,
    state text DEFAULT 'closed'::text NOT NULL,
    failure_count integer DEFAULT 0 NOT NULL,
    success_count integer DEFAULT 0 NOT NULL,
    last_failure timestamp with time zone,
    last_success timestamp with time zone,
    opened_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT circuit_breakers_state_check CHECK ((state = ANY (ARRAY['closed'::text, 'open'::text])))
);

-- Name: cost_counters; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.cost_counters (
    tenant_id text NOT NULL,
    plan_tier text NOT NULL,
    metric text NOT NULL,
    period_start timestamp with time zone NOT NULL,
    period_end timestamp with time zone NOT NULL,
    value bigint DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT cost_counters_metric_check CHECK ((metric = ANY (ARRAY['egress_bytes'::text, 'docr_pulls'::text, 'build_minutes'::text, 'cpu_core_seconds'::text, 'mem_gb_seconds'::text]))),
    CONSTRAINT cost_counters_plan_tier_check CHECK ((plan_tier = ANY (ARRAY['starter'::text, 'pro'::text, 'team'::text, 'enterprise'::text])))
);

ALTER TABLE ONLY public.cost_counters FORCE ROW LEVEL SECURITY;

-- Name: custom_domains; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.custom_domains (
    id text NOT NULL,
    tenant_id text NOT NULL,
    project_name text NOT NULL,
    app_name text NOT NULL,
    environment text NOT NULL,
    domain text NOT NULL,
    status text DEFAULT 'pending_verification'::text NOT NULL,
    verification_token text NOT NULL,
    verified_at timestamp with time zone,
    tls_status text DEFAULT 'pending'::text,
    tls_expires_at timestamp with time zone,
    failure_reason text,
    last_cname_check timestamp with time zone,
    cname_consecutive_failures integer DEFAULT 0 NOT NULL,
    cf_zone_id text,
    cf_zone_status text DEFAULT 'none'::text,
    cf_nameservers text[],
    dns_records_imported boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT custom_domains_cf_zone_status_check CHECK ((cf_zone_status = ANY (ARRAY['none'::text, 'pending'::text, 'active'::text, 'failed'::text, 'removed'::text]))),
    CONSTRAINT custom_domains_status_check CHECK ((status = ANY (ARRAY['pending_verification'::text, 'verified'::text, 'pending_ns'::text, 'ns_active'::text, 'provisioning'::text, 'active'::text, 'degraded'::text, 'failed'::text, 'removing'::text]))),
    CONSTRAINT custom_domains_tls_status_check CHECK ((tls_status = ANY (ARRAY['pending'::text, 'issuing'::text, 'issued'::text, 'failed'::text])))
);

ALTER TABLE ONLY public.custom_domains FORCE ROW LEVEL SECURITY;

-- Name: delivery_activation_effects; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.delivery_activation_effects (
    environment_uid uuid NOT NULL,
    operation_id uuid NOT NULL,
    tenant_id text NOT NULL,
    project_id text NOT NULL,
    environment text NOT NULL,
    release_id text NOT NULL,
    build_id text NOT NULL,
    duration_seconds integer NOT NULL,
    release_created_at timestamp with time zone NOT NULL,
    activated_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    claimed_until timestamp with time zone,
    CONSTRAINT delivery_activation_effects_duration_seconds_check CHECK ((duration_seconds >= 0))
);

ALTER TABLE ONLY public.delivery_activation_effects FORCE ROW LEVEL SECURITY;

-- Name: delivery_cell_observation_sessions; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.delivery_cell_observation_sessions (
    cell_id text NOT NULL,
    session_id uuid NOT NULL,
    observation_session bigint NOT NULL,
    opened_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT delivery_cell_observation_sessions_observation_session_check CHECK ((observation_session >= 1))
);

-- Name: delivery_cell_observations; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.delivery_cell_observations (
    cell_id text NOT NULL,
    session_id uuid NOT NULL,
    observation_session bigint NOT NULL,
    report_seq bigint NOT NULL,
    session_first_seq bigint NOT NULL,
    reported_at timestamp with time zone NOT NULL,
    seen_at timestamp with time zone NOT NULL,
    observation_timeout interval NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    clock_high_water timestamp with time zone NOT NULL,
    CONSTRAINT delivery_cell_observations_check CHECK (((seen_at >= reported_at) AND (session_first_seq <= report_seq))),
    CONSTRAINT delivery_cell_observations_clock CHECK ((clock_high_water >= seen_at)),
    CONSTRAINT delivery_cell_observations_observation_session_check CHECK ((observation_session >= 1)),
    CONSTRAINT delivery_cell_observations_observation_timeout_check CHECK ((observation_timeout > '00:00:00'::interval)),
    CONSTRAINT delivery_cell_observations_report_seq_check CHECK ((report_seq >= 1)),
    CONSTRAINT delivery_cell_observations_session_first_seq_check CHECK ((session_first_seq >= 1))
);

-- Name: delivery_cell_states; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.delivery_cell_states (
    environment_uid uuid NOT NULL,
    cell_id text NOT NULL,
    tenant_id text NOT NULL,
    acked_resource_uid text NOT NULL,
    acked_epoch bigint NOT NULL,
    acked_revision bigint NOT NULL,
    status_uid text,
    status_epoch bigint,
    status_revision bigint,
    status_generation bigint,
    status_observed_generation bigint,
    status_ready boolean DEFAULT false NOT NULL,
    status_digest text,
    status_received_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    status_version bigint DEFAULT 1 NOT NULL,
    status_base_version bigint,
    status_components jsonb,
    unobservable_session bigint,
    unobservable_seq bigint,
    unobservable_reason text,
    progress_operation_id uuid,
    progress_consumed interval DEFAULT '00:00:00'::interval NOT NULL,
    progress_counted_session bigint,
    progress_counted_seq bigint DEFAULT 0 NOT NULL,
    progress_counted_at timestamp with time zone,
    status_session bigint,
    evidence_session bigint,
    evidence_seq bigint,
    CONSTRAINT delivery_cell_states_acked_epoch_check CHECK ((acked_epoch >= 1)),
    CONSTRAINT delivery_cell_states_acked_resource_uid_check CHECK ((acked_resource_uid <> ''::text)),
    CONSTRAINT delivery_cell_states_acked_revision_check CHECK ((acked_revision >= 1)),
    CONSTRAINT delivery_cell_states_components_array CHECK (((status_components IS NULL) OR (jsonb_typeof(status_components) = 'array'::text))),
    CONSTRAINT delivery_cell_states_components_with_status CHECK (((status_components IS NULL) OR (status_uid IS NOT NULL))),
    CONSTRAINT delivery_cell_states_evidence CHECK ((((evidence_session IS NULL) = (evidence_seq IS NULL)) AND (evidence_seq >= 1))),
    CONSTRAINT delivery_cell_states_progress_counted CHECK ((((progress_counted_at IS NULL) OR (progress_counted_session IS NOT NULL)) AND (progress_consumed >= '00:00:00'::interval))),
    CONSTRAINT delivery_cell_states_status_base_version CHECK (((status_base_version IS NULL) OR ((status_base_version >= 1) AND (status_base_version < status_version)))),
    CONSTRAINT delivery_cell_states_status_of_acked_key CHECK (((status_uid IS NULL) OR ((status_epoch = acked_epoch) AND (status_revision = acked_revision)))),
    CONSTRAINT delivery_cell_states_status_version_check CHECK ((status_version >= 1)),
    CONSTRAINT delivery_cell_states_status_whole CHECK ((((status_uid IS NULL) = (status_epoch IS NULL)) AND ((status_uid IS NULL) = (status_revision IS NULL)) AND ((status_uid IS NULL) = (status_generation IS NULL)) AND ((status_uid IS NULL) = (status_observed_generation IS NULL)) AND ((status_uid IS NULL) = (status_digest IS NULL)) AND ((status_uid IS NULL) = (status_received_at IS NULL)) AND ((status_uid IS NULL) = (status_base_version IS NULL)) AND ((status_uid IS NOT NULL) OR (NOT status_ready)))),
    CONSTRAINT delivery_cell_states_unobservable_reason CHECK ((unobservable_reason = ANY (ARRAY['DUPLICATE_REGISTRATION'::text, 'APP_NAMESPACE_AMBIGUOUS'::text, 'RELEASE_MISSING'::text, 'READ_FAILED'::text]))),
    CONSTRAINT delivery_cell_states_unobservable_whole CHECK ((((unobservable_session IS NULL) = (unobservable_seq IS NULL)) AND ((unobservable_session IS NULL) = (unobservable_reason IS NULL))))
);

ALTER TABLE ONLY public.delivery_cell_states FORCE ROW LEVEL SECURITY;

-- Name: delivery_certification_requests; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.delivery_certification_requests (
    request_id uuid DEFAULT gen_random_uuid() NOT NULL,
    environment_uid uuid NOT NULL,
    tenant_id text NOT NULL,
    operation_id uuid NOT NULL,
    revision bigint NOT NULL,
    cell_id text NOT NULL,
    observation_session bigint NOT NULL,
    status_version bigint NOT NULL,
    issued_at timestamp with time zone NOT NULL,
    valid_until timestamp with time zone NOT NULL,
    closed_at timestamp with time zone,
    CONSTRAINT delivery_certification_requests_check CHECK (((valid_until > issued_at) AND ((closed_at IS NULL) OR (closed_at >= issued_at))))
);

ALTER TABLE ONLY public.delivery_certification_requests FORCE ROW LEVEL SECURITY;

-- Name: delivery_deletion_cells; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.delivery_deletion_cells (
    environment_uid uuid NOT NULL,
    cell_id text NOT NULL,
    tenant_id text NOT NULL,
    placement_epoch bigint NOT NULL,
    revision bigint NOT NULL,
    confirmed_at timestamp with time zone
);

ALTER TABLE ONLY public.delivery_deletion_cells FORCE ROW LEVEL SECURITY;

-- Name: delivery_deletions; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.delivery_deletions (
    environment_uid uuid NOT NULL,
    tenant_id text NOT NULL,
    operation_id uuid NOT NULL,
    revision bigint NOT NULL,
    placement_epoch bigint NOT NULL,
    requested_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone,
    terminal_event_id bigint,
    CONSTRAINT delivery_deletions_completed CHECK (((completed_at IS NULL) = (terminal_event_id IS NULL)))
);

ALTER TABLE ONLY public.delivery_deletions FORCE ROW LEVEL SECURITY;

-- Name: delivery_operations; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.delivery_operations (
    environment_uid uuid NOT NULL,
    operation_id uuid NOT NULL,
    tenant_id text NOT NULL,
    operation_kind text NOT NULL,
    revision bigint,
    release_id text,
    source_environment_uid uuid,
    correlation_id text,
    state text DEFAULT 'in_flight'::text NOT NULL,
    reason_code text DEFAULT ''::text NOT NULL,
    reason text DEFAULT ''::text NOT NULL,
    terminal_event_key text,
    terminal_event_id bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    finished_at timestamp with time zone,
    request_digest text,
    pending_snapshot bytea,
    superseded_by uuid,
    configuration jsonb DEFAULT '{}'::jsonb NOT NULL,
    configuration_seq bigint,
    snapshot_configuration_version bigint,
    rendered_configuration jsonb,
    folded_into_operation_id uuid,
    starting_at timestamp with time zone,
    CONSTRAINT delivery_operations_configuration_check CHECK (((jsonb_typeof(configuration) = 'object'::text) AND (octet_length((configuration)::text) <= 65536))),
    CONSTRAINT delivery_operations_configuration_seq_check CHECK ((configuration_seq >= 1)),
    CONSTRAINT delivery_operations_correlation_id_check CHECK (((correlation_id IS NULL) OR (octet_length(correlation_id) <= 128))),
    CONSTRAINT delivery_operations_finished CHECK ((((state = ANY (ARRAY['pending'::text, 'starting'::text, 'in_flight'::text])) = (finished_at IS NULL)) AND ((state = ANY (ARRAY['pending'::text, 'starting'::text, 'in_flight'::text])) = (terminal_event_key IS NULL)) AND ((state = ANY (ARRAY['pending'::text, 'starting'::text, 'in_flight'::text])) = (terminal_event_id IS NULL)))),
    CONSTRAINT delivery_operations_member CHECK ((((folded_into_operation_id IS NULL) OR public.delivery_is_configuration_kind(operation_kind)) AND (folded_into_operation_id IS DISTINCT FROM operation_id) AND ((state <> ALL (ARRAY['starting'::text, 'in_flight'::text])) OR (folded_into_operation_id IS NULL)))),
    CONSTRAINT delivery_operations_operation_id_check CHECK ((operation_id <> '00000000-0000-0000-0000-000000000000'::uuid)),
    CONSTRAINT delivery_operations_operation_kind_check CHECK ((operation_kind = ANY (ARRAY['deploy'::text, 'rollback'::text, 'promote'::text, 'scale'::text, 'pause'::text, 'resume'::text, 'domain'::text, 'remove_app'::text]))),
    CONSTRAINT delivery_operations_pending CHECK ((((pending_snapshot IS NULL) OR ((state = 'pending'::text) AND (snapshot_configuration_version IS NOT NULL))) AND ((state <> 'pending'::text) OR (request_digest IS NOT NULL)) AND ((state <> ALL (ARRAY['pending'::text, 'starting'::text, 'superseded'::text])) OR (revision IS NULL)) AND ((state <> 'in_flight'::text) OR (revision IS NOT NULL)) AND ((state <> 'succeeded'::text) OR ((revision IS NULL) = (folded_into_operation_id IS NOT NULL))) AND ((revision IS NULL) = (rendered_configuration IS NULL)) AND ((state <> 'starting'::text) OR (starting_at IS NOT NULL)) AND ((state = 'superseded'::text) = (superseded_by IS NOT NULL)))),
    CONSTRAINT delivery_operations_reason_check CHECK ((octet_length(reason) <= 1024)),
    CONSTRAINT delivery_operations_reason_code CHECK ((public.delivery_reason_code_fits(state, reason_code) AND ((state <> 'succeeded'::text) OR (reason = ''::text)))),
    CONSTRAINT delivery_operations_release_of_kind CHECK (((public.delivery_is_configuration_kind(operation_kind) = (release_id IS NULL)) AND ((release_id IS NULL) OR ((release_id <> ''::text) AND (octet_length(release_id) <= 128))) AND (public.delivery_is_configuration_kind(operation_kind) = (configuration_seq IS NOT NULL)) AND (public.delivery_is_configuration_kind(operation_kind) = (configuration <> '{}'::jsonb)))),
    CONSTRAINT delivery_operations_rendered_configuration_check CHECK ((jsonb_typeof(rendered_configuration) = 'object'::text)),
    CONSTRAINT delivery_operations_request_digest_check CHECK ((request_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT delivery_operations_snapshot_configuration_version_check CHECK ((snapshot_configuration_version >= 0)),
    CONSTRAINT delivery_operations_source_of_promote CHECK ((((operation_kind = 'promote'::text) = (source_environment_uid IS NOT NULL)) AND (source_environment_uid IS DISTINCT FROM environment_uid))),
    CONSTRAINT delivery_operations_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'starting'::text, 'in_flight'::text, 'succeeded'::text, 'failed'::text, 'cancelled'::text, 'superseded'::text])))
);

ALTER TABLE ONLY public.delivery_operations FORCE ROW LEVEL SECURITY;

-- Name: delivery_restores; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.delivery_restores (
    restore_generation bigint NOT NULL,
    history_complete boolean NOT NULL,
    began_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT delivery_restores_restore_generation_check CHECK ((restore_generation >= 2))
);

-- Name: delivery_retired_uids; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.delivery_retired_uids (
    environment_uid uuid NOT NULL,
    cell_id text NOT NULL,
    tenant_id text NOT NULL,
    resource_uid text NOT NULL,
    retired_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT delivery_retired_uids_resource_uid_check CHECK ((resource_uid <> ''::text))
);

ALTER TABLE ONLY public.delivery_retired_uids FORCE ROW LEVEL SECURITY;

-- Name: early_access_grants; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.early_access_grants (
    email_sha256 text NOT NULL,
    wave text NOT NULL,
    granted_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT early_access_grants_email_sha256_check CHECK ((email_sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT early_access_grants_wave_check CHECK ((wave ~ '^[a-z0-9][a-z0-9-]{0,62}$'::text))
);

-- Name: environment_demands; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.environment_demands (
    tenant_id text NOT NULL,
    project_id text NOT NULL,
    environment text NOT NULL,
    cell_id text NOT NULL,
    cpu_millis bigint NOT NULL,
    memory_bytes bigint NOT NULL,
    reserved_cpu_millis bigint NOT NULL,
    reserved_memory_bytes bigint NOT NULL,
    admitted_at timestamp with time zone NOT NULL,
    CONSTRAINT environment_demands_cpu_millis_check CHECK ((cpu_millis >= 0)),
    CONSTRAINT environment_demands_memory_bytes_check CHECK ((memory_bytes >= 0)),
    CONSTRAINT environment_demands_reserved_cpu_millis_check CHECK ((reserved_cpu_millis >= 0)),
    CONSTRAINT environment_demands_reserved_memory_bytes_check CHECK ((reserved_memory_bytes >= 0))
);

ALTER TABLE ONLY public.environment_demands FORCE ROW LEVEL SECURITY;

-- Name: environment_targets; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.environment_targets (
    tenant_id text NOT NULL,
    project_id text NOT NULL,
    environment text NOT NULL,
    desired_release_id text NOT NULL,
    active_release_id text,
    updated_by text NOT NULL,
    correlation_id text NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    kind text DEFAULT 'permanent'::text NOT NULL,
    last_replicas_ready_value integer,
    last_replicas_ready_at timestamp with time zone,
    CONSTRAINT environment_targets_kind_check CHECK ((kind = ANY (ARRAY['permanent'::text, 'preview'::text])))
);

ALTER TABLE ONLY public.environment_targets FORCE ROW LEVEL SECURITY;

-- Name: github_installations; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.github_installations (
    id bigint NOT NULL,
    account_login text NOT NULL,
    account_type text DEFAULT 'User'::text NOT NULL,
    tenant_id text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    verified_at timestamp with time zone,
    verified_by text
);

ALTER TABLE ONLY public.github_installations FORCE ROW LEVEL SECURITY;

-- Name: github_webhook_deliveries; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.github_webhook_deliveries (
    delivery_id text NOT NULL,
    event_type text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    payload bytea,
    state text DEFAULT 'pending'::text NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    lease_until timestamp with time zone,
    lease_token uuid,
    last_error text DEFAULT ''::text NOT NULL,
    completed_at timestamp with time zone,
    subject text,
    seq bigint NOT NULL,
    CONSTRAINT github_webhook_deliveries_completed_at_check CHECK (((state = ANY (ARRAY['completed'::text, 'superseded'::text])) = (completed_at IS NOT NULL))),
    CONSTRAINT github_webhook_deliveries_last_error_size_check CHECK ((octet_length(last_error) <= 4096)),
    CONSTRAINT github_webhook_deliveries_payload_size_check CHECK (((payload IS NULL) OR (octet_length(payload) <= 10485760))),
    CONSTRAINT github_webhook_deliveries_pending_payload_check CHECK (((state <> 'pending'::text) OR (payload IS NOT NULL))),
    CONSTRAINT github_webhook_deliveries_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'completed'::text, 'dead'::text, 'superseded'::text])))
);

-- Name: github_webhook_deliveries_seq_seq; Type: SEQUENCE; Schema: public; Owner: -

ALTER TABLE public.github_webhook_deliveries ALTER COLUMN seq ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME public.github_webhook_deliveries_seq_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);

-- Name: idempotency_keys; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.idempotency_keys (
    key text NOT NULL,
    tenant_id text NOT NULL,
    endpoint text NOT NULL,
    request_hash text NOT NULL,
    response_status integer NOT NULL,
    response_body jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL
);

ALTER TABLE ONLY public.idempotency_keys FORCE ROW LEVEL SECURITY;

-- Name: launch_credit_grants; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.launch_credit_grants (
    account_id text NOT NULL,
    tenant_id text NOT NULL,
    email_sha256 text NOT NULL,
    status text DEFAULT 'pending'::text NOT NULL,
    amount_minor bigint NOT NULL,
    currency text NOT NULL,
    stripe_customer_id text,
    grant_transaction_id text,
    granted_at timestamp with time zone,
    expires_at timestamp with time zone,
    expiry_transaction_id text,
    expired_at timestamp with time zone,
    removed_minor bigint,
    attempts integer DEFAULT 0 NOT NULL,
    last_error text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT launch_credit_grants_amount_minor_check CHECK ((amount_minor > 0)),
    CONSTRAINT launch_credit_grants_attempts_check CHECK ((attempts >= 0)),
    CONSTRAINT launch_credit_grants_check CHECK (((removed_minor >= 0) AND (removed_minor <= amount_minor))),
    CONSTRAINT launch_credit_grants_check1 CHECK (((status = 'pending'::text) OR ((stripe_customer_id IS NOT NULL) AND (granted_at IS NOT NULL) AND (expires_at IS NOT NULL)))),
    CONSTRAINT launch_credit_grants_check2 CHECK (((status <> 'expired'::text) OR ((expired_at IS NOT NULL) AND (removed_minor IS NOT NULL)))),
    CONSTRAINT launch_credit_grants_currency_check CHECK ((currency ~ '^[a-z]{3}$'::text)),
    CONSTRAINT launch_credit_grants_email_sha256_check CHECK ((email_sha256 ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT launch_credit_grants_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'granted'::text, 'expired'::text])))
);

-- Name: leader_generations; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.leader_generations (
    name text NOT NULL,
    cell_id text DEFAULT 'cell-0'::text NOT NULL,
    holder text NOT NULL,
    generation_id bigint DEFAULT 1 NOT NULL,
    acquired_at timestamp with time zone DEFAULT now() NOT NULL,
    heartbeat_at timestamp with time zone DEFAULT now() NOT NULL
);

-- Name: legal_terms_acceptances; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.legal_terms_acceptances (
    identity_id text NOT NULL,
    email text DEFAULT ''::text NOT NULL,
    terms_version text NOT NULL,
    accepted_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT legal_terms_acceptances_identity_id_check CHECK (((char_length(identity_id) >= 1) AND (char_length(identity_id) <= 200))),
    CONSTRAINT legal_terms_acceptances_terms_version_check CHECK (((char_length(terms_version) >= 1) AND (char_length(terms_version) <= 100)))
);

-- Name: lens_alert_rules; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.lens_alert_rules (
    id text NOT NULL,
    subject text NOT NULL,
    tenant_id text NOT NULL,
    name text NOT NULL,
    metric text NOT NULL,
    comparator text NOT NULL,
    threshold double precision NOT NULL,
    window_seconds integer NOT NULL,
    webhook_id text NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    status text DEFAULT 'OK'::text NOT NULL,
    last_evaluated_at timestamp with time zone,
    last_triggered_at timestamp with time zone,
    renotify_interval_seconds integer,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    monitor_id text,
    prompt_name text,
    CONSTRAINT lens_alert_rules_comparator_check CHECK ((comparator = ANY (ARRAY['gt'::text, 'gte'::text, 'lt'::text, 'lte'::text]))),
    CONSTRAINT lens_alert_rules_metric_check CHECK ((metric = ANY (ARRAY['error_rate'::text, 'cost'::text, 'p95_latency'::text, 'monitor_breach'::text, 'prompt_resolutions'::text]))),
    CONSTRAINT lens_alert_rules_monitor_pairing_check CHECK (((metric = 'monitor_breach'::text) = (monitor_id IS NOT NULL))),
    CONSTRAINT lens_alert_rules_name_check CHECK (((length(name) >= 1) AND (length(name) <= 64))),
    CONSTRAINT lens_alert_rules_prompt_pairing_check CHECK (((metric = 'prompt_resolutions'::text) = (prompt_name IS NOT NULL))),
    CONSTRAINT lens_alert_rules_renotify_interval_seconds_check CHECK (((renotify_interval_seconds IS NULL) OR (renotify_interval_seconds > 0))),
    CONSTRAINT lens_alert_rules_status_check CHECK ((status = ANY (ARRAY['OK'::text, 'TRIGGERED'::text]))),
    CONSTRAINT lens_alert_rules_window_seconds_check CHECK ((window_seconds > 0))
);

ALTER TABLE ONLY public.lens_alert_rules FORCE ROW LEVEL SECURITY;

-- Name: lens_dashboards; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.lens_dashboards (
    id text NOT NULL,
    tenant_id text NOT NULL,
    created_by text NOT NULL,
    name text NOT NULL,
    config jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT lens_dashboards_name_check CHECK (((length(name) >= 1) AND (length(name) <= 64)))
);

-- Name: lens_fired_alerts; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.lens_fired_alerts (
    id text NOT NULL,
    rule_id text NOT NULL,
    tenant_id text NOT NULL,
    metric text NOT NULL,
    comparator text NOT NULL,
    threshold double precision NOT NULL,
    value double precision NOT NULL,
    fired_at timestamp with time zone NOT NULL,
    transition_id text NOT NULL,
    delivery_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT lens_fired_alerts_comparator_check CHECK ((comparator = ANY (ARRAY['gt'::text, 'gte'::text, 'lt'::text, 'lte'::text]))),
    CONSTRAINT lens_fired_alerts_metric_check CHECK ((metric = ANY (ARRAY['error_rate'::text, 'cost'::text, 'p95_latency'::text, 'monitor_breach'::text, 'prompt_resolutions'::text])))
);

-- Name: lens_saved_views; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.lens_saved_views (
    id text NOT NULL,
    subject text NOT NULL,
    tenant_id text NOT NULL,
    name text NOT NULL,
    query_string text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT lens_saved_views_name_check CHECK (((length(name) >= 1) AND (length(name) <= 64))),
    CONSTRAINT lens_saved_views_query_string_check CHECK (((length(query_string) >= 1) AND (length(query_string) <= 4096)))
);

ALTER TABLE ONLY public.lens_saved_views FORCE ROW LEVEL SECURITY;

-- Name: loop_runtime_api_keys; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.loop_runtime_api_keys (
    id text NOT NULL,
    subject text NOT NULL,
    tenant_id text NOT NULL,
    key_name text NOT NULL,
    key_hash text NOT NULL,
    key_prefix text NOT NULL,
    scopes jsonb NOT NULL,
    expires_at timestamp with time zone,
    last_used_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    revoked_at timestamp with time zone,
    bff_minted boolean DEFAULT false NOT NULL,
    rotated_from text,
    account_id text NOT NULL,
    CONSTRAINT loop_runtime_api_keys_key_name_check CHECK (((length(key_name) >= 1) AND (length(key_name) <= 64))),
    CONSTRAINT loop_runtime_api_keys_scopes_check CHECK ((jsonb_typeof(scopes) = 'array'::text))
);

ALTER TABLE ONLY public.loop_runtime_api_keys FORCE ROW LEVEL SECURITY;

-- Name: memory_exports; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.memory_exports (
    id text NOT NULL,
    subject text NOT NULL,
    tenant_id text NOT NULL,
    display_name text,
    status text NOT NULL,
    file_path text,
    error_message text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone,
    CONSTRAINT memory_exports_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'running'::text, 'succeeded'::text, 'failed'::text])))
);

ALTER TABLE ONLY public.memory_exports FORCE ROW LEVEL SECURITY;

-- Name: memory_webhook_deliveries; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.memory_webhook_deliveries (
    id text NOT NULL,
    webhook_id text NOT NULL,
    event_type text NOT NULL,
    payload jsonb NOT NULL,
    status text NOT NULL,
    attempt_count integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone,
    last_response_status integer,
    last_response_body text,
    last_error_message text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone,
    CONSTRAINT memory_webhook_deliveries_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'delivering'::text, 'delivered'::text, 'failed'::text, 'dead_letter'::text])))
);

-- Name: memory_webhooks; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.memory_webhooks (
    id text NOT NULL,
    subject text NOT NULL,
    tenant_id text NOT NULL,
    url text NOT NULL,
    label text NOT NULL,
    events jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    revoked_at timestamp with time zone,
    secret text,
    CONSTRAINT memory_webhooks_events_check CHECK ((jsonb_typeof(events) = 'array'::text)),
    CONSTRAINT memory_webhooks_label_check CHECK (((length(label) >= 1) AND (length(label) <= 64))),
    CONSTRAINT memory_webhooks_url_check CHECK ((url ~* '^https?://'::text))
);

ALTER TABLE ONLY public.memory_webhooks FORCE ROW LEVEL SECURITY;

-- Name: metering_config; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.metering_config (
    id boolean DEFAULT true NOT NULL,
    enabled boolean DEFAULT false NOT NULL,
    CONSTRAINT metering_config_singleton CHECK ((id = true))
);

-- Name: metering_cursor; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.metering_cursor (
    tenant_id text NOT NULL,
    metric text NOT NULL,
    cell_id text NOT NULL,
    last_metered_at timestamp with time zone NOT NULL
);

ALTER TABLE ONLY public.metering_cursor FORCE ROW LEVEL SECURITY;

-- Name: plan_limits; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.plan_limits (
    plan text NOT NULL,
    metric text NOT NULL,
    hard_limit integer,
    soft_limit integer
);

-- Name: platform_events; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.platform_events (
    id bigint NOT NULL,
    idempotency_key text NOT NULL,
    event_type text NOT NULL,
    tenant_id text NOT NULL,
    correlation_id text,
    payload jsonb NOT NULL,
    occurred_at timestamp with time zone DEFAULT now() NOT NULL,
    drained_at timestamp with time zone,
    source text NOT NULL,
    CONSTRAINT platform_events_event_type_check CHECK ((event_type ~ '^[a-z][a-z_]*(\.[a-z][a-z_]*)+$'::text)),
    CONSTRAINT platform_events_idempotency_key_check CHECK (((length(idempotency_key) >= 1) AND (length(idempotency_key) <= 200))),
    CONSTRAINT platform_events_payload_check CHECK ((jsonb_typeof(payload) = 'object'::text)),
    CONSTRAINT platform_events_source_check CHECK (((length(source) >= 1) AND (length(source) <= 253)))
);

ALTER TABLE ONLY public.platform_events FORCE ROW LEVEL SECURITY;

-- Name: platform_events_id_seq; Type: SEQUENCE; Schema: public; Owner: -

CREATE SEQUENCE public.platform_events_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

-- Name: platform_events_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -

ALTER SEQUENCE public.platform_events_id_seq OWNED BY public.platform_events.id;

-- Name: preview_environments; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.preview_environments (
    id text NOT NULL,
    tenant_id text NOT NULL,
    project_id text NOT NULL,
    pr_number integer NOT NULL,
    branch text NOT NULL,
    commit_sha text NOT NULL,
    status text DEFAULT 'creating'::text NOT NULL,
    url text,
    build_id text,
    release_id text,
    repo_full_name text,
    installation_id bigint,
    expires_at timestamp with time zone NOT NULL,
    cell_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone,
    CONSTRAINT preview_environments_id_format CHECK ((id ~~ 'prev-%'::text)),
    CONSTRAINT preview_environments_pr_number_check CHECK ((pr_number > 0)),
    CONSTRAINT preview_environments_status_check CHECK ((status = ANY (ARRAY['creating'::text, 'active'::text, 'expiring'::text, 'deleting'::text, 'deleted'::text, 'failed'::text, 'cleanup_failed'::text])))
);

ALTER TABLE ONLY public.preview_environments FORCE ROW LEVEL SECURITY;

-- Name: preview_slot; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.preview_slot (
    tenant_id text NOT NULL,
    project_id text NOT NULL,
    active_pr_number integer,
    active_branch text,
    active_release_id text,
    url text,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT preview_slot_all_or_nothing CHECK ((((active_pr_number IS NULL) AND (active_branch IS NULL) AND (url IS NULL)) OR ((active_pr_number IS NOT NULL) AND (active_branch IS NOT NULL))))
);

ALTER TABLE ONLY public.preview_slot FORCE ROW LEVEL SECURITY;

-- Name: project_deletions; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.project_deletions (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    tenant_id text NOT NULL,
    project_id text NOT NULL,
    project_name text NOT NULL,
    environment text DEFAULT ''::text NOT NULL,
    environments text[] DEFAULT '{}'::text[] NOT NULL,
    state text DEFAULT 'deleting'::text NOT NULL,
    step text DEFAULT ''::text NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    last_error text DEFAULT ''::text NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    lease_until timestamp with time zone,
    requested_by text NOT NULL,
    correlation_id text DEFAULT ''::text NOT NULL,
    requested_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone,
    CONSTRAINT project_deletions_attempts_check CHECK ((attempts >= 0)),
    CONSTRAINT project_deletions_check CHECK (((state = 'deleted'::text) = (completed_at IS NOT NULL))),
    CONSTRAINT project_deletions_state_check CHECK ((state = ANY (ARRAY['deleting'::text, 'deleted'::text])))
);

ALTER TABLE ONLY public.project_deletions FORCE ROW LEVEL SECURITY;

-- Name: project_repositories; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.project_repositories (
    id text NOT NULL,
    tenant_id text NOT NULL,
    project_name text NOT NULL,
    provider text DEFAULT 'github'::text NOT NULL,
    repo_full_name text NOT NULL,
    repo_id bigint,
    installation_id bigint NOT NULL,
    default_branch text DEFAULT 'main'::text NOT NULL,
    auto_deploy boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

ALTER TABLE ONLY public.project_repositories FORCE ROW LEVEL SECURITY;

-- Name: projects; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.projects (
    id text NOT NULL,
    tenant_id text NOT NULL,
    name text NOT NULL,
    created_by text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

ALTER TABLE ONLY public.projects FORCE ROW LEVEL SECURITY;

-- Name: registry_repository_deletions; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.registry_repository_deletions (
    repository_path text NOT NULL,
    tenant_id text NOT NULL,
    project_name text NOT NULL,
    reason text NOT NULL,
    requested_at timestamp with time zone DEFAULT now() NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    last_error text DEFAULT ''::text NOT NULL,
    deleted_at timestamp with time zone,
    CONSTRAINT registry_repository_deletions_attempts_check CHECK ((attempts >= 0)),
    CONSTRAINT registry_repository_deletions_reason_check CHECK ((reason = ANY (ARRAY['project'::text, 'team'::text, 'sweep'::text])))
);

ALTER TABLE ONLY public.registry_repository_deletions FORCE ROW LEVEL SECURITY;

-- Name: release_app_attestations; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.release_app_attestations (
    id text NOT NULL,
    release_id text NOT NULL,
    tenant_id text NOT NULL,
    app_name text NOT NULL,
    image_digest text NOT NULL,
    image_signature text,
    signed_at timestamp with time zone,
    sbom_s3_key text,
    sbom_format text,
    sbom_component_count integer,
    cell_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    sbom_status text DEFAULT 'pending'::text NOT NULL,
    sbom_failure text,
    sbom_attempts integer DEFAULT 0 NOT NULL,
    CONSTRAINT release_app_attestations_digest_format CHECK ((image_digest ~~ 'sha256:%'::text)),
    CONSTRAINT release_app_attestations_id_format CHECK ((id ~~ 'raa-%'::text)),
    CONSTRAINT release_app_attestations_sbom_attempts_nonneg CHECK ((sbom_attempts >= 0)),
    CONSTRAINT release_app_attestations_sbom_count_nonneg CHECK (((sbom_component_count IS NULL) OR (sbom_component_count >= 0))),
    CONSTRAINT release_app_attestations_sbom_failed_says_why CHECK (((sbom_status <> 'failed'::text) OR (sbom_failure IS NOT NULL))),
    CONSTRAINT release_app_attestations_sbom_format_value CHECK (((sbom_format IS NULL) OR (sbom_format = ANY (ARRAY['cyclonedx-json'::text, 'spdx-json'::text])))),
    CONSTRAINT release_app_attestations_sbom_ready_named CHECK (((sbom_status <> 'ready'::text) OR (sbom_s3_key IS NOT NULL))),
    CONSTRAINT release_app_attestations_sbom_status_value CHECK ((sbom_status = ANY (ARRAY['pending'::text, 'ready'::text, 'failed'::text])))
);

ALTER TABLE ONLY public.release_app_attestations FORCE ROW LEVEL SECURITY;

-- Name: releases; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.releases (
    id text NOT NULL,
    build_id text NOT NULL,
    tenant_id text NOT NULL,
    project_id text NOT NULL,
    environment text NOT NULL,
    status text NOT NULL,
    correlation_id text NOT NULL,
    created_by text NOT NULL,
    git_commit text,
    git_mirror_status text DEFAULT 'pending'::text NOT NULL,
    artifacts jsonb,
    side_effects jsonb,
    apps jsonb,
    cell_id text NOT NULL,
    processing_by text,
    processing_since timestamp with time zone,
    image_digest text,
    image_signature text,
    image_signed_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    image_attestation_rekor_url text,
    project_ref text,
    CONSTRAINT releases_status_check CHECK ((status = ANY (ARRAY['READY'::text, 'PENDING'::text, 'ACTIVE'::text, 'GIT_MIRROR_FAILED'::text, 'SYNC_FAILED'::text, 'DRIFT_ALERT'::text, 'SUPERSEDED'::text, 'ROLLING_BACK'::text, 'ROLLED_BACK'::text, 'ROLLBACK_FAILED'::text, 'CANCELLED'::text, 'ARCHIVED'::text])))
);

ALTER TABLE ONLY public.releases FORCE ROW LEVEL SECURITY;

-- Name: rollbacks; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.rollbacks (
    id text NOT NULL,
    tenant_id text NOT NULL,
    project_id text NOT NULL,
    environment text NOT NULL,
    from_release_id text NOT NULL,
    from_build_id text NOT NULL,
    to_release_id text NOT NULL,
    to_build_id text NOT NULL,
    status text DEFAULT 'IN_PROGRESS'::text NOT NULL,
    failure_reason text DEFAULT ''::text NOT NULL,
    created_by text NOT NULL,
    correlation_id text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    finished_at timestamp with time zone,
    project_ref text,
    operation_id uuid,
    counted_at timestamp with time zone,
    CONSTRAINT rollbacks_status_check CHECK ((status = ANY (ARRAY['IN_PROGRESS'::text, 'SUCCEEDED'::text, 'FAILED'::text])))
);

ALTER TABLE ONLY public.rollbacks FORCE ROW LEVEL SECURITY;

-- Name: scale_sync_queue; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.scale_sync_queue (
    tenant_id text NOT NULL,
    project_id text NOT NULL,
    environment text NOT NULL,
    requested_at timestamp with time zone DEFAULT now() NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    last_error text DEFAULT ''::text NOT NULL,
    CONSTRAINT scale_sync_queue_attempts_check CHECK ((attempts >= 0))
);

ALTER TABLE ONLY public.scale_sync_queue FORCE ROW LEVEL SECURITY;

-- Name: schema_migrations; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.schema_migrations (
    version bigint NOT NULL,
    dirty boolean NOT NULL
);

-- Name: secrets; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.secrets (
    id text NOT NULL,
    tenant_id text NOT NULL,
    project_id text DEFAULT ''::text NOT NULL,
    environment text DEFAULT ''::text NOT NULL,
    app text DEFAULT ''::text NOT NULL,
    name text NOT NULL,
    encrypted_value bytea NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

ALTER TABLE ONLY public.secrets FORCE ROW LEVEL SECURITY;

-- Name: source_archive_deletions; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.source_archive_deletions (
    tenant_id text NOT NULL,
    digest text NOT NULL,
    object_id uuid NOT NULL,
    requested_at timestamp with time zone DEFAULT now() NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT '-infinity'::timestamp with time zone NOT NULL,
    last_error text,
    CONSTRAINT source_archive_deletions_attempts_check CHECK ((attempts >= 0)),
    CONSTRAINT source_archive_deletions_digest_check CHECK ((digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT source_archive_deletions_tenant_id_check CHECK ((tenant_id <> ''::text))
);

ALTER TABLE ONLY public.source_archive_deletions FORCE ROW LEVEL SECURITY;

-- Name: source_archives; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.source_archives (
    tenant_id text NOT NULL,
    source_ref text NOT NULL,
    digest text NOT NULL,
    size_bytes bigint NOT NULL,
    origin text NOT NULL,
    commit_sha text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    last_used_at timestamp with time zone DEFAULT now() NOT NULL,
    object_id uuid,
    CONSTRAINT source_archives_digest_check CHECK ((digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT source_archives_origin_check CHECK ((origin = ANY (ARRAY['upload'::text, 'github'::text]))),
    CONSTRAINT source_archives_size_bytes_check CHECK ((size_bytes > 0)),
    CONSTRAINT source_archives_source_ref_check CHECK ((source_ref <> ''::text))
);

ALTER TABLE ONLY public.source_archives FORCE ROW LEVEL SECURITY;

-- Name: source_publications; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.source_publications (
    publication_id uuid DEFAULT gen_random_uuid() NOT NULL,
    tenant_id text NOT NULL,
    source_ref text NOT NULL,
    digest text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT source_publications_digest_check CHECK ((digest ~ '^[0-9a-f]{64}$'::text))
);

ALTER TABLE ONLY public.source_publications FORCE ROW LEVEL SECURITY;

-- Name: source_uploads; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.source_uploads (
    id bigint NOT NULL,
    tenant_id text NOT NULL,
    source_ref text NOT NULL,
    commit_sha text DEFAULT ''::text NOT NULL,
    tree_modified boolean DEFAULT false NOT NULL,
    uploaded_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT source_uploads_commit_sha_check CHECK (((commit_sha = ''::text) OR (commit_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'::text)))
);

ALTER TABLE ONLY public.source_uploads FORCE ROW LEVEL SECURITY;

-- Name: source_uploads_id_seq; Type: SEQUENCE; Schema: public; Owner: -

CREATE SEQUENCE public.source_uploads_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

-- Name: source_uploads_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -

ALTER SEQUENCE public.source_uploads_id_seq OWNED BY public.source_uploads.id;

-- Name: sse_events; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.sse_events (
    id bigint NOT NULL,
    build_id text NOT NULL,
    event_type text NOT NULL,
    data jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

-- Name: sse_events_id_seq; Type: SEQUENCE; Schema: public; Owner: -

CREATE SEQUENCE public.sse_events_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

-- Name: sse_events_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -

ALTER SEQUENCE public.sse_events_id_seq OWNED BY public.sse_events.id;

-- Name: storage_objects; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.storage_objects (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    tenant_id text NOT NULL,
    name text NOT NULL,
    size_bytes bigint NOT NULL,
    mime_type text DEFAULT 'application/octet-stream'::text NOT NULL,
    status text DEFAULT 'pending'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT storage_objects_size_bytes_check CHECK ((size_bytes >= 0)),
    CONSTRAINT storage_objects_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'committed'::text])))
);

-- Name: subscriptions; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.subscriptions (
    id text NOT NULL,
    tenant_id text NOT NULL,
    stripe_customer_id text,
    stripe_subscription_id text,
    plan text DEFAULT 'starter'::text NOT NULL,
    status text DEFAULT 'active'::text NOT NULL,
    current_period_start timestamp with time zone,
    current_period_end timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    stripe_subscription_item_id text,
    account_id text NOT NULL,
    amount_minor bigint,
    currency text,
    delinquent_since timestamp with time zone,
    cancel_at_period_end boolean DEFAULT false NOT NULL,
    CONSTRAINT subscriptions_delinquent_since_check CHECK (((status = ANY (ARRAY['past_due'::text, 'unpaid'::text])) = (delinquent_since IS NOT NULL))),
    CONSTRAINT subscriptions_plan_check CHECK ((plan = ANY (ARRAY['starter'::text, 'pro'::text, 'team'::text, 'enterprise'::text]))),
    CONSTRAINT subscriptions_status_check CHECK ((status = ANY (ARRAY['active'::text, 'trialing'::text, 'past_due'::text, 'unpaid'::text, 'canceled'::text, 'incomplete'::text, 'incomplete_expired'::text, 'paused'::text])))
);

ALTER TABLE ONLY public.subscriptions FORCE ROW LEVEL SECURITY;

-- Name: team_invites; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.team_invites (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    tenant_id text NOT NULL,
    email text NOT NULL,
    role text NOT NULL,
    invited_by text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    accepted_at timestamp with time zone,
    accepted_by text,
    CONSTRAINT team_invites_check CHECK ((expires_at > created_at)),
    CONSTRAINT team_invites_check1 CHECK (((accepted_at IS NULL) = (accepted_by IS NULL))),
    CONSTRAINT team_invites_email_check CHECK (((email = lower(btrim(email))) AND (email ~ '^[^@[:space:]]+@[^@[:space:]]+$'::text) AND (length(email) <= 320))),
    CONSTRAINT team_invites_role_check CHECK ((role = ANY (ARRAY['admin'::text, 'member'::text])))
);

ALTER TABLE ONLY public.team_invites FORCE ROW LEVEL SECURITY;

-- Name: tenant_members; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.tenant_members (
    tenant_id text NOT NULL,
    user_id text NOT NULL,
    role text DEFAULT 'member'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT tenant_members_role_check CHECK ((role = ANY (ARRAY['owner'::text, 'admin'::text, 'member'::text])))
);

ALTER TABLE ONLY public.tenant_members FORCE ROW LEVEL SECURITY;

-- Name: tenant_tombstones; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.tenant_tombstones (
    tenant_id text NOT NULL,
    tenant_slug text NOT NULL,
    deleted_at timestamp with time zone DEFAULT now() NOT NULL,
    requested_by text NOT NULL,
    reason text NOT NULL,
    resources_cleaned jsonb DEFAULT '{}'::jsonb NOT NULL,
    resources_failed jsonb,
    anonymized_at timestamp with time zone,
    requested_by_user_id text
);

ALTER TABLE ONLY public.tenant_tombstones FORCE ROW LEVEL SECURITY;

-- Name: tenants; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.tenants (
    id text NOT NULL,
    display_name text DEFAULT ''::text NOT NULL,
    slug text NOT NULL,
    owner_id text NOT NULL,
    cell_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    account_id text NOT NULL
);

ALTER TABLE ONLY public.tenants FORCE ROW LEVEL SECURITY;

-- Name: tenants_pending_deletion; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.tenants_pending_deletion (
    tenant_id text NOT NULL,
    requested_at timestamp with time zone DEFAULT now() NOT NULL,
    requested_by text NOT NULL,
    reason text NOT NULL,
    grace_until timestamp with time zone,
    force boolean DEFAULT false NOT NULL,
    attempt_count integer DEFAULT 0 NOT NULL,
    last_error text,
    last_error_at timestamp with time zone,
    state text DEFAULT 'pending'::text NOT NULL,
    step text DEFAULT ''::text NOT NULL,
    started_at timestamp with time zone,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    lease_until timestamp with time zone,
    lease_token uuid,
    last_error_code text,
    last_error_kind text,
    requested_by_user_id text,
    CONSTRAINT tenants_pending_deletion_last_error_kind_check CHECK ((last_error_kind = ANY (ARRAY['waiting'::text, 'error'::text]))),
    CONSTRAINT tenants_pending_deletion_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'deleting'::text])))
);

ALTER TABLE ONLY public.tenants_pending_deletion FORCE ROW LEVEL SECURITY;

-- Name: usage_records; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.usage_records (
    id text NOT NULL,
    tenant_id text NOT NULL,
    metric text NOT NULL,
    quantity bigint DEFAULT 0 NOT NULL,
    period_start timestamp with time zone NOT NULL,
    period_end timestamp with time zone NOT NULL,
    reported_to_stripe boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

ALTER TABLE ONLY public.usage_records FORCE ROW LEVEL SECURITY;

-- Name: user_identity_map; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.user_identity_map (
    kratos_identity_id text NOT NULL,
    user_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

-- Name: users; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.users (
    id text NOT NULL,
    email text NOT NULL,
    github_id bigint,
    display_name text DEFAULT ''::text NOT NULL,
    username text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    active_tenant_id text
);

-- Name: waitlist_email_hashes; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.waitlist_email_hashes (
    email_sha256 text NOT NULL,
    imported_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT waitlist_email_hashes_email_sha256_check CHECK ((email_sha256 ~ '^[0-9a-f]{64}$'::text))
);

-- Name: webhook_events; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.webhook_events (
    event_id text NOT NULL,
    event_type text NOT NULL,
    status text DEFAULT 'processed'::text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    processed_at timestamp with time zone DEFAULT now() NOT NULL,
    last_error text,
    attempt_count integer DEFAULT 1 NOT NULL,
    payload_hash text
);

-- Name: work_queue; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.work_queue (
    id bigint NOT NULL,
    queue text NOT NULL,
    payload jsonb NOT NULL,
    status text DEFAULT 'pending'::text NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    max_attempts integer DEFAULT 3 NOT NULL,
    claimed_by text,
    claimed_at timestamp with time zone,
    completed_at timestamp with time zone,
    error text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

-- Name: work_queue_id_seq; Type: SEQUENCE; Schema: public; Owner: -

CREATE SEQUENCE public.work_queue_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

-- Name: work_queue_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -

ALTER SEQUENCE public.work_queue_id_seq OWNED BY public.work_queue.id;

-- Name: workflow_results_probes; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.workflow_results_probes (
    probed_at timestamp with time zone NOT NULL
);

ALTER TABLE ONLY public.workflow_results_probes FORCE ROW LEVEL SECURITY;

-- Name: workflow_run_intents; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.workflow_run_intents (
    run_id uuid NOT NULL,
    pod_uid text NOT NULL,
    tenant_id text NOT NULL,
    state text DEFAULT 'open'::text NOT NULL,
    granted_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    resolved_at timestamp with time zone,
    CONSTRAINT workflow_run_intents_resolved CHECK (((state = 'open'::text) = (resolved_at IS NULL))),
    CONSTRAINT workflow_run_intents_state_check CHECK ((state = ANY (ARRAY['open'::text, 'recorded'::text, 'sealed'::text])))
);

ALTER TABLE ONLY public.workflow_run_intents FORCE ROW LEVEL SECURITY;

-- Name: workflow_run_outputs; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.workflow_run_outputs (
    output_id uuid DEFAULT gen_random_uuid() NOT NULL,
    run_id uuid NOT NULL,
    pod_uid text NOT NULL,
    tenant_id text NOT NULL,
    job_uid text NOT NULL,
    object_key text NOT NULL,
    object_version text NOT NULL,
    size_bytes bigint NOT NULL,
    digest text NOT NULL,
    declared_size bigint NOT NULL,
    declared_digest text NOT NULL,
    intact boolean GENERATED ALWAYS AS (((digest = declared_digest) AND (size_bytes = declared_size))) STORED,
    record_seq bigint NOT NULL,
    recorded_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    collected_at timestamp with time zone,
    CONSTRAINT workflow_run_outputs_declared_digest_check CHECK ((declared_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT workflow_run_outputs_declared_size_check CHECK ((declared_size >= 0)),
    CONSTRAINT workflow_run_outputs_digest_check CHECK ((digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT workflow_run_outputs_job_uid_check CHECK (((octet_length(job_uid) >= 1) AND (octet_length(job_uid) <= 128))),
    CONSTRAINT workflow_run_outputs_object_key_check CHECK (((octet_length(object_key) >= 1) AND (octet_length(object_key) <= 1024))),
    CONSTRAINT workflow_run_outputs_object_version_check CHECK (((octet_length(object_version) >= 1) AND (octet_length(object_version) <= 1024))),
    CONSTRAINT workflow_run_outputs_size_bytes_check CHECK ((size_bytes >= 0))
);

ALTER TABLE ONLY public.workflow_run_outputs FORCE ROW LEVEL SECURITY;

-- Name: workflow_run_outputs_record_seq_seq; Type: SEQUENCE; Schema: public; Owner: -

ALTER TABLE public.workflow_run_outputs ALTER COLUMN record_seq ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME public.workflow_run_outputs_record_seq_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);

-- Name: workflow_run_pods; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.workflow_run_pods (
    run_id uuid NOT NULL,
    pod_uid text NOT NULL,
    tenant_id text NOT NULL,
    job_uid text NOT NULL,
    state text DEFAULT 'admitted'::text NOT NULL,
    admitted_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    ended_at timestamp with time zone,
    CONSTRAINT workflow_run_pods_ended CHECK (((state = 'admitted'::text) = (ended_at IS NULL))),
    CONSTRAINT workflow_run_pods_job_uid_check CHECK (((octet_length(job_uid) >= 1) AND (octet_length(job_uid) <= 128))),
    CONSTRAINT workflow_run_pods_pod_uid_check CHECK (((octet_length(pod_uid) >= 1) AND (octet_length(pod_uid) <= 128))),
    CONSTRAINT workflow_run_pods_state_check CHECK ((state = ANY (ARRAY['admitted'::text, 'succeeded'::text, 'failed'::text, 'lost'::text])))
);

ALTER TABLE ONLY public.workflow_run_pods FORCE ROW LEVEL SECURITY;

-- Name: workflow_run_report_arrivals; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.workflow_run_report_arrivals (
    run_id uuid NOT NULL,
    report_id uuid NOT NULL,
    stamp_slot bigint NOT NULL,
    arrived_slot bigint NOT NULL
);

ALTER TABLE ONLY public.workflow_run_report_arrivals FORCE ROW LEVEL SECURITY;

-- Name: workflow_run_reports_used; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.workflow_run_reports_used (
    run_id uuid NOT NULL,
    report_id uuid NOT NULL,
    stamp_slot bigint NOT NULL,
    used_in_slot bigint NOT NULL
);

ALTER TABLE ONLY public.workflow_run_reports_used FORCE ROW LEVEL SECURITY;

-- Name: workflow_stages; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.workflow_stages (
    workflow_id uuid NOT NULL,
    stage integer NOT NULL,
    tenant_id text NOT NULL,
    component text NOT NULL,
    active_deadline_seconds integer NOT NULL,
    cpu_millis bigint NOT NULL,
    memory_bytes bigint NOT NULL,
    snapshot bytea NOT NULL,
    snapshot_digest text NOT NULL,
    CONSTRAINT workflow_stages_active_deadline_seconds_check CHECK ((active_deadline_seconds > 0)),
    CONSTRAINT workflow_stages_component_check CHECK ((component ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'::text)),
    CONSTRAINT workflow_stages_cpu_millis_check CHECK ((cpu_millis >= 0)),
    CONSTRAINT workflow_stages_memory_bytes_check CHECK ((memory_bytes >= 0)),
    CONSTRAINT workflow_stages_snapshot_digest CHECK ((snapshot_digest = encode(sha256(snapshot), 'hex'::text))),
    CONSTRAINT workflow_stages_stage_check CHECK ((stage >= 1))
);

ALTER TABLE ONLY public.workflow_stages FORCE ROW LEVEL SECURITY;

-- Name: workflows; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.workflows (
    workflow_id uuid DEFAULT gen_random_uuid() NOT NULL,
    tenant_id text NOT NULL,
    environment_uid uuid NOT NULL,
    operation_id uuid NOT NULL,
    component text NOT NULL,
    request_digest text NOT NULL,
    revision bigint NOT NULL,
    cell_id text NOT NULL,
    placement_epoch bigint NOT NULL,
    stage_count integer NOT NULL,
    output_deadline_slots integer NOT NULL,
    deadline_slot_ms integer NOT NULL,
    output_retention_seconds integer NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT workflows_component_check CHECK ((component ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'::text)),
    CONSTRAINT workflows_deadline_slot_ms_check CHECK (((deadline_slot_ms >= 1000) AND (deadline_slot_ms <= 3600000))),
    CONSTRAINT workflows_operation_id_check CHECK ((operation_id <> '00000000-0000-0000-0000-000000000000'::uuid)),
    CONSTRAINT workflows_output_deadline_slots_check CHECK ((output_deadline_slots > 0)),
    CONSTRAINT workflows_output_retention_seconds_check CHECK ((output_retention_seconds > 0)),
    CONSTRAINT workflows_placement_epoch_check CHECK ((placement_epoch >= 1)),
    CONSTRAINT workflows_request_digest_check CHECK ((request_digest ~ '^[0-9a-f]{64}$'::text)),
    CONSTRAINT workflows_stage_count_check CHECK (((stage_count >= 1) AND (stage_count <= 16)))
);

ALTER TABLE ONLY public.workflows FORCE ROW LEVEL SECURITY;

-- Name: workspace_webhook_deliveries; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.workspace_webhook_deliveries (
    id text NOT NULL,
    webhook_id text NOT NULL,
    transition_id text NOT NULL,
    tenant_id text NOT NULL,
    event_type text NOT NULL,
    payload jsonb NOT NULL,
    status text NOT NULL,
    attempt_count integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone,
    claimed_at timestamp with time zone,
    claimed_by text,
    last_response_status integer,
    last_response_body text,
    last_error_message text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone,
    CONSTRAINT workspace_webhook_deliveries_status_check CHECK ((status = ANY (ARRAY['pending'::text, 'delivering'::text, 'delivered'::text, 'failed'::text, 'dead_letter'::text])))
);

ALTER TABLE ONLY public.workspace_webhook_deliveries FORCE ROW LEVEL SECURITY;

-- Name: workspace_webhooks; Type: TABLE; Schema: public; Owner: -

CREATE TABLE public.workspace_webhooks (
    id text NOT NULL,
    subject text NOT NULL,
    tenant_id text NOT NULL,
    url text NOT NULL,
    label text NOT NULL,
    events jsonb NOT NULL,
    secret text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    revoked_at timestamp with time zone,
    CONSTRAINT workspace_webhooks_events_check CHECK ((jsonb_typeof(events) = 'array'::text)),
    CONSTRAINT workspace_webhooks_label_check CHECK (((length(label) >= 1) AND (length(label) <= 64))),
    CONSTRAINT workspace_webhooks_url_check CHECK ((url ~* '^https?://'::text))
);

ALTER TABLE ONLY public.workspace_webhooks FORCE ROW LEVEL SECURITY;

-- Name: audit_log id; Type: DEFAULT; Schema: public; Owner: -

ALTER TABLE ONLY public.audit_log ALTER COLUMN id SET DEFAULT nextval('public.audit_log_id_seq'::regclass);

-- Name: platform_events id; Type: DEFAULT; Schema: public; Owner: -

ALTER TABLE ONLY public.platform_events ALTER COLUMN id SET DEFAULT nextval('public.platform_events_id_seq'::regclass);

-- Name: source_uploads id; Type: DEFAULT; Schema: public; Owner: -

ALTER TABLE ONLY public.source_uploads ALTER COLUMN id SET DEFAULT nextval('public.source_uploads_id_seq'::regclass);

-- Name: sse_events id; Type: DEFAULT; Schema: public; Owner: -

ALTER TABLE ONLY public.sse_events ALTER COLUMN id SET DEFAULT nextval('public.sse_events_id_seq'::regclass);

-- Name: work_queue id; Type: DEFAULT; Schema: public; Owner: -

ALTER TABLE ONLY public.work_queue ALTER COLUMN id SET DEFAULT nextval('public.work_queue_id_seq'::regclass);

-- Name: account_limit_overrides account_limit_overrides_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.account_limit_overrides
    ADD CONSTRAINT account_limit_overrides_pkey PRIMARY KEY (account_id, metric);

-- Name: account_members account_members_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.account_members
    ADD CONSTRAINT account_members_pkey PRIMARY KEY (account_id, user_id);

-- Name: accounts accounts_owner_id_key; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.accounts
    ADD CONSTRAINT accounts_owner_id_key UNIQUE (owner_id);

-- Name: accounts accounts_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.accounts
    ADD CONSTRAINT accounts_pkey PRIMARY KEY (id);

-- Name: app_scaling_config app_scaling_config_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.app_scaling_config
    ADD CONSTRAINT app_scaling_config_pkey PRIMARY KEY (id);

-- Name: app_scaling_config app_scaling_config_tenant_id_project_id_environment_app_nam_key; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.app_scaling_config
    ADD CONSTRAINT app_scaling_config_tenant_id_project_id_environment_app_nam_key UNIQUE (tenant_id, project_id, environment, app_name);

-- Name: artifact_invites artifact_invites_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.artifact_invites
    ADD CONSTRAINT artifact_invites_pkey PRIMARY KEY (artifact_id, email);

-- Name: artifacts artifacts_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.artifacts
    ADD CONSTRAINT artifacts_pkey PRIMARY KEY (id);

-- Name: audit_log audit_log_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.audit_log
    ADD CONSTRAINT audit_log_pkey PRIMARY KEY (id);

-- Name: builds builds_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.builds
    ADD CONSTRAINT builds_pkey PRIMARY KEY (id);

-- Name: cells cells_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.cells
    ADD CONSTRAINT cells_pkey PRIMARY KEY (cell_id);

-- Name: circuit_breakers circuit_breakers_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.circuit_breakers
    ADD CONSTRAINT circuit_breakers_pkey PRIMARY KEY (key);

-- Name: cost_counters cost_counters_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.cost_counters
    ADD CONSTRAINT cost_counters_pkey PRIMARY KEY (tenant_id, metric, period_start);

-- Name: custom_domains custom_domains_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.custom_domains
    ADD CONSTRAINT custom_domains_pkey PRIMARY KEY (id);

-- Name: delivery_activation_effects delivery_activation_effects_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_activation_effects
    ADD CONSTRAINT delivery_activation_effects_pkey PRIMARY KEY (environment_uid, operation_id);

-- Name: delivery_cell_observation_sessions delivery_cell_observation_sessions_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_cell_observation_sessions
    ADD CONSTRAINT delivery_cell_observation_sessions_pkey PRIMARY KEY (cell_id, session_id);

-- Name: delivery_cell_observations delivery_cell_observations_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_cell_observations
    ADD CONSTRAINT delivery_cell_observations_pkey PRIMARY KEY (cell_id);

-- Name: delivery_cell_states delivery_cell_states_acked_resource_uid_length; Type: CHECK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE public.delivery_cell_states
    ADD CONSTRAINT delivery_cell_states_acked_resource_uid_length CHECK ((octet_length(acked_resource_uid) <= 128)) NOT VALID;

-- Name: delivery_cell_states delivery_cell_states_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_cell_states
    ADD CONSTRAINT delivery_cell_states_pkey PRIMARY KEY (environment_uid, cell_id);

-- Name: delivery_cell_states delivery_cell_states_status_uid_length; Type: CHECK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE public.delivery_cell_states
    ADD CONSTRAINT delivery_cell_states_status_uid_length CHECK ((octet_length(status_uid) <= 128)) NOT VALID;

-- Name: delivery_certification_requests delivery_certification_requests_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_certification_requests
    ADD CONSTRAINT delivery_certification_requests_pkey PRIMARY KEY (request_id);

-- Name: delivery_commands delivery_commands_acked_resource_uid_length; Type: CHECK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE public.delivery_commands
    ADD CONSTRAINT delivery_commands_acked_resource_uid_length CHECK ((octet_length(acked_resource_uid) <= 128)) NOT VALID;

-- Name: delivery_commands delivery_commands_key; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_commands
    ADD CONSTRAINT delivery_commands_key UNIQUE (environment_uid, cell_id, placement_epoch, revision, kind);

-- Name: delivery_commands delivery_commands_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_commands
    ADD CONSTRAINT delivery_commands_pkey PRIMARY KEY (id);

-- Name: delivery_deletion_cells delivery_deletion_cells_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_deletion_cells
    ADD CONSTRAINT delivery_deletion_cells_pkey PRIMARY KEY (environment_uid, cell_id);

-- Name: delivery_deletions delivery_deletions_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_deletions
    ADD CONSTRAINT delivery_deletions_pkey PRIMARY KEY (environment_uid);

-- Name: delivery_environments delivery_environments_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_environments
    ADD CONSTRAINT delivery_environments_pkey PRIMARY KEY (environment_uid);

-- Name: delivery_environments delivery_environments_uid_tenant; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_environments
    ADD CONSTRAINT delivery_environments_uid_tenant UNIQUE (environment_uid, tenant_id);

-- Name: delivery_operations delivery_operations_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_operations
    ADD CONSTRAINT delivery_operations_pkey PRIMARY KEY (environment_uid, operation_id);

-- Name: delivery_restores delivery_restores_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_restores
    ADD CONSTRAINT delivery_restores_pkey PRIMARY KEY (restore_generation);

-- Name: delivery_retired_uids delivery_retired_uids_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_retired_uids
    ADD CONSTRAINT delivery_retired_uids_pkey PRIMARY KEY (environment_uid, cell_id, resource_uid);

-- Name: delivery_retired_uids delivery_retired_uids_resource_uid_length; Type: CHECK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE public.delivery_retired_uids
    ADD CONSTRAINT delivery_retired_uids_resource_uid_length CHECK ((octet_length(resource_uid) <= 128)) NOT VALID;

-- Name: delivery_revisions delivery_revisions_command_key; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_revisions
    ADD CONSTRAINT delivery_revisions_command_key UNIQUE (environment_uid, revision, tenant_id, placement_epoch, cell_id, snapshot_digest);

-- Name: delivery_revisions delivery_revisions_component_bound; Type: CHECK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE public.delivery_revisions
    ADD CONSTRAINT delivery_revisions_component_bound CHECK ((cardinality(public.delivery_required_components(snapshot)) <= 64)) NOT VALID;

-- Name: delivery_revisions delivery_revisions_operation; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_revisions
    ADD CONSTRAINT delivery_revisions_operation UNIQUE (environment_uid, operation_id);

-- Name: delivery_revisions delivery_revisions_operation_revision; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_revisions
    ADD CONSTRAINT delivery_revisions_operation_revision UNIQUE (environment_uid, revision, operation_id);

-- Name: delivery_revisions delivery_revisions_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_revisions
    ADD CONSTRAINT delivery_revisions_pkey PRIMARY KEY (environment_uid, revision);

-- Name: early_access_grants early_access_grants_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.early_access_grants
    ADD CONSTRAINT early_access_grants_pkey PRIMARY KEY (email_sha256);

-- Name: environment_demands environment_demands_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.environment_demands
    ADD CONSTRAINT environment_demands_pkey PRIMARY KEY (tenant_id, project_id, environment);

-- Name: environment_targets environment_targets_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.environment_targets
    ADD CONSTRAINT environment_targets_pkey PRIMARY KEY (tenant_id, project_id, environment);

-- Name: github_installations github_installations_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.github_installations
    ADD CONSTRAINT github_installations_pkey PRIMARY KEY (id);

-- Name: github_webhook_deliveries github_webhook_deliveries_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.github_webhook_deliveries
    ADD CONSTRAINT github_webhook_deliveries_pkey PRIMARY KEY (delivery_id);

-- Name: idempotency_keys idempotency_keys_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.idempotency_keys
    ADD CONSTRAINT idempotency_keys_pkey PRIMARY KEY (tenant_id, key);

-- Name: launch_credit_grants launch_credit_grants_email_sha256_key; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.launch_credit_grants
    ADD CONSTRAINT launch_credit_grants_email_sha256_key UNIQUE (email_sha256);

-- Name: launch_credit_grants launch_credit_grants_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.launch_credit_grants
    ADD CONSTRAINT launch_credit_grants_pkey PRIMARY KEY (account_id);

-- Name: leader_generations leader_generations_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.leader_generations
    ADD CONSTRAINT leader_generations_pkey PRIMARY KEY (name, cell_id);

-- Name: legal_terms_acceptances legal_terms_acceptances_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.legal_terms_acceptances
    ADD CONSTRAINT legal_terms_acceptances_pkey PRIMARY KEY (identity_id, terms_version);

-- Name: lens_alert_rules lens_alert_rules_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.lens_alert_rules
    ADD CONSTRAINT lens_alert_rules_pkey PRIMARY KEY (id);

-- Name: lens_dashboards lens_dashboards_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.lens_dashboards
    ADD CONSTRAINT lens_dashboards_pkey PRIMARY KEY (id);

-- Name: lens_fired_alerts lens_fired_alerts_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.lens_fired_alerts
    ADD CONSTRAINT lens_fired_alerts_pkey PRIMARY KEY (id);

-- Name: lens_saved_views lens_saved_views_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.lens_saved_views
    ADD CONSTRAINT lens_saved_views_pkey PRIMARY KEY (id);

-- Name: loop_runtime_api_keys loop_runtime_api_keys_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.loop_runtime_api_keys
    ADD CONSTRAINT loop_runtime_api_keys_pkey PRIMARY KEY (id);

-- Name: memory_exports memory_exports_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.memory_exports
    ADD CONSTRAINT memory_exports_pkey PRIMARY KEY (id);

-- Name: memory_webhook_deliveries memory_webhook_deliveries_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.memory_webhook_deliveries
    ADD CONSTRAINT memory_webhook_deliveries_pkey PRIMARY KEY (id);

-- Name: memory_webhooks memory_webhooks_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.memory_webhooks
    ADD CONSTRAINT memory_webhooks_pkey PRIMARY KEY (id);

-- Name: metering_config metering_config_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.metering_config
    ADD CONSTRAINT metering_config_pkey PRIMARY KEY (id);

-- Name: metering_cursor metering_cursor_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.metering_cursor
    ADD CONSTRAINT metering_cursor_pkey PRIMARY KEY (tenant_id, metric, cell_id);

-- Name: plan_limits plan_limits_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.plan_limits
    ADD CONSTRAINT plan_limits_pkey PRIMARY KEY (plan, metric);

-- Name: platform_events platform_events_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.platform_events
    ADD CONSTRAINT platform_events_pkey PRIMARY KEY (id);

-- Name: platform_events platform_events_source_idempotency_key_key; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.platform_events
    ADD CONSTRAINT platform_events_source_idempotency_key_key UNIQUE (source, idempotency_key);

-- Name: preview_environments preview_environments_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.preview_environments
    ADD CONSTRAINT preview_environments_pkey PRIMARY KEY (id);

-- Name: preview_slot preview_slot_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.preview_slot
    ADD CONSTRAINT preview_slot_pkey PRIMARY KEY (tenant_id, project_id);

-- Name: project_deletions project_deletions_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.project_deletions
    ADD CONSTRAINT project_deletions_pkey PRIMARY KEY (id);

-- Name: project_repositories project_repositories_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.project_repositories
    ADD CONSTRAINT project_repositories_pkey PRIMARY KEY (id);

-- Name: project_repositories project_repositories_repo_full_name_key; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.project_repositories
    ADD CONSTRAINT project_repositories_repo_full_name_key UNIQUE (repo_full_name);

-- Name: projects projects_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.projects
    ADD CONSTRAINT projects_pkey PRIMARY KEY (id);

-- Name: projects projects_tenant_id_name_key; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.projects
    ADD CONSTRAINT projects_tenant_id_name_key UNIQUE (tenant_id, name);

-- Name: registry_repository_deletions registry_repository_deletions_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.registry_repository_deletions
    ADD CONSTRAINT registry_repository_deletions_pkey PRIMARY KEY (repository_path);

-- Name: release_app_attestations release_app_attestations_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.release_app_attestations
    ADD CONSTRAINT release_app_attestations_pkey PRIMARY KEY (id);

-- Name: release_app_attestations release_app_attestations_unique_app; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.release_app_attestations
    ADD CONSTRAINT release_app_attestations_unique_app UNIQUE (release_id, app_name);

-- Name: releases releases_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.releases
    ADD CONSTRAINT releases_pkey PRIMARY KEY (id);

-- Name: rollbacks rollbacks_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.rollbacks
    ADD CONSTRAINT rollbacks_pkey PRIMARY KEY (id);

-- Name: scale_sync_queue scale_sync_queue_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.scale_sync_queue
    ADD CONSTRAINT scale_sync_queue_pkey PRIMARY KEY (tenant_id, project_id, environment);

-- Name: schema_migrations schema_migrations_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.schema_migrations
    ADD CONSTRAINT schema_migrations_pkey PRIMARY KEY (version);

-- Name: secrets secrets_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.secrets
    ADD CONSTRAINT secrets_pkey PRIMARY KEY (id);

-- Name: secrets secrets_tenant_id_project_id_environment_app_name_key; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.secrets
    ADD CONSTRAINT secrets_tenant_id_project_id_environment_app_name_key UNIQUE (tenant_id, project_id, environment, app, name);

-- Name: source_archive_deletions source_archive_deletions_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.source_archive_deletions
    ADD CONSTRAINT source_archive_deletions_pkey PRIMARY KEY (tenant_id, object_id);

-- Name: source_archives source_archives_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.source_archives
    ADD CONSTRAINT source_archives_pkey PRIMARY KEY (tenant_id, source_ref);

-- Name: source_publications source_publications_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.source_publications
    ADD CONSTRAINT source_publications_pkey PRIMARY KEY (publication_id);

-- Name: source_uploads source_uploads_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.source_uploads
    ADD CONSTRAINT source_uploads_pkey PRIMARY KEY (id);

-- Name: sse_events sse_events_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.sse_events
    ADD CONSTRAINT sse_events_pkey PRIMARY KEY (id);

-- Name: storage_objects storage_objects_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.storage_objects
    ADD CONSTRAINT storage_objects_pkey PRIMARY KEY (id);

-- Name: storage_objects storage_objects_tenant_name_uniq; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.storage_objects
    ADD CONSTRAINT storage_objects_tenant_name_uniq UNIQUE (tenant_id, name);

-- Name: subscriptions subscriptions_account_id_key; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.subscriptions
    ADD CONSTRAINT subscriptions_account_id_key UNIQUE (account_id);

-- Name: subscriptions subscriptions_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.subscriptions
    ADD CONSTRAINT subscriptions_pkey PRIMARY KEY (id);

-- Name: team_invites team_invites_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.team_invites
    ADD CONSTRAINT team_invites_pkey PRIMARY KEY (id);

-- Name: tenant_members tenant_members_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.tenant_members
    ADD CONSTRAINT tenant_members_pkey PRIMARY KEY (tenant_id, user_id);

-- Name: tenant_tombstones tenant_tombstones_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.tenant_tombstones
    ADD CONSTRAINT tenant_tombstones_pkey PRIMARY KEY (tenant_id);

-- Name: tenants_pending_deletion tenants_pending_deletion_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.tenants_pending_deletion
    ADD CONSTRAINT tenants_pending_deletion_pkey PRIMARY KEY (tenant_id);

-- Name: tenants tenants_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.tenants
    ADD CONSTRAINT tenants_pkey PRIMARY KEY (id);

-- Name: usage_records usage_records_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.usage_records
    ADD CONSTRAINT usage_records_pkey PRIMARY KEY (id);

-- Name: user_identity_map user_identity_map_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.user_identity_map
    ADD CONSTRAINT user_identity_map_pkey PRIMARY KEY (kratos_identity_id);

-- Name: users users_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.users
    ADD CONSTRAINT users_pkey PRIMARY KEY (id);

-- Name: waitlist_email_hashes waitlist_email_hashes_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.waitlist_email_hashes
    ADD CONSTRAINT waitlist_email_hashes_pkey PRIMARY KEY (email_sha256);

-- Name: webhook_events webhook_events_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.webhook_events
    ADD CONSTRAINT webhook_events_pkey PRIMARY KEY (event_id);

-- Name: work_queue work_queue_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.work_queue
    ADD CONSTRAINT work_queue_pkey PRIMARY KEY (id);

-- Name: workflow_results_probes workflow_results_probes_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_results_probes
    ADD CONSTRAINT workflow_results_probes_pkey PRIMARY KEY (probed_at);

-- Name: workflow_run_intents workflow_run_intents_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_run_intents
    ADD CONSTRAINT workflow_run_intents_pkey PRIMARY KEY (run_id, pod_uid);

-- Name: workflow_run_outputs workflow_run_outputs_attempt; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_run_outputs
    ADD CONSTRAINT workflow_run_outputs_attempt UNIQUE (run_id, pod_uid);

-- Name: workflow_run_outputs workflow_run_outputs_key; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_run_outputs
    ADD CONSTRAINT workflow_run_outputs_key UNIQUE (object_key);

-- Name: workflow_run_outputs workflow_run_outputs_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_run_outputs
    ADD CONSTRAINT workflow_run_outputs_pkey PRIMARY KEY (output_id);

-- Name: workflow_run_pods workflow_run_pods_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_run_pods
    ADD CONSTRAINT workflow_run_pods_pkey PRIMARY KEY (run_id, pod_uid);

-- Name: workflow_run_report_arrivals workflow_run_report_arrivals_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_run_report_arrivals
    ADD CONSTRAINT workflow_run_report_arrivals_pkey PRIMARY KEY (run_id, report_id, arrived_slot);

-- Name: workflow_run_reports_used workflow_run_reports_used_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_run_reports_used
    ADD CONSTRAINT workflow_run_reports_used_pkey PRIMARY KEY (run_id, report_id);

-- Name: workflow_runs workflow_runs_attempt; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_runs
    ADD CONSTRAINT workflow_runs_attempt UNIQUE (workflow_id, stage, attempt);

-- Name: workflow_runs workflow_runs_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_runs
    ADD CONSTRAINT workflow_runs_pkey PRIMARY KEY (run_id);

-- Name: workflow_runs workflow_runs_run_tenant; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_runs
    ADD CONSTRAINT workflow_runs_run_tenant UNIQUE (run_id, tenant_id);

-- Name: workflow_stages workflow_stages_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_stages
    ADD CONSTRAINT workflow_stages_pkey PRIMARY KEY (workflow_id, stage);

-- Name: workflows workflows_id_tenant; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflows
    ADD CONSTRAINT workflows_id_tenant UNIQUE (workflow_id, tenant_id);

-- Name: workflows workflows_operation; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflows
    ADD CONSTRAINT workflows_operation UNIQUE (environment_uid, operation_id, component);

-- Name: workflows workflows_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflows
    ADD CONSTRAINT workflows_pkey PRIMARY KEY (workflow_id);

-- Name: workspace_webhook_deliveries workspace_webhook_deliveries_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workspace_webhook_deliveries
    ADD CONSTRAINT workspace_webhook_deliveries_pkey PRIMARY KEY (id);

-- Name: workspace_webhook_deliveries workspace_webhook_deliveries_webhook_id_transition_id_key; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workspace_webhook_deliveries
    ADD CONSTRAINT workspace_webhook_deliveries_webhook_id_transition_id_key UNIQUE (webhook_id, transition_id);

-- Name: workspace_webhooks workspace_webhooks_pkey; Type: CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workspace_webhooks
    ADD CONSTRAINT workspace_webhooks_pkey PRIMARY KEY (id);

-- Name: account_members_one_owned_account_per_user; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX account_members_one_owned_account_per_user ON public.account_members USING btree (user_id) WHERE (role = 'owner'::text);

-- Name: account_members_one_owner_per_account; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX account_members_one_owner_per_account ON public.account_members USING btree (account_id) WHERE (role = 'owner'::text);

-- Name: delivery_activation_effects_order; Type: INDEX; Schema: public; Owner: -

CREATE INDEX delivery_activation_effects_order ON public.delivery_activation_effects USING btree (activated_at, environment_uid, operation_id);

-- Name: delivery_certification_requests_environment_version; Type: INDEX; Schema: public; Owner: -

CREATE INDEX delivery_certification_requests_environment_version ON public.delivery_certification_requests USING btree (environment_uid, status_version);

-- Name: delivery_deletion_cells_pending; Type: INDEX; Schema: public; Owner: -

CREATE INDEX delivery_deletion_cells_pending ON public.delivery_deletion_cells USING btree (environment_uid) WHERE (confirmed_at IS NULL);

-- Name: delivery_operations_configuration_order; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX delivery_operations_configuration_order ON public.delivery_operations USING btree (environment_uid, operation_kind, configuration_seq) WHERE (configuration_seq IS NOT NULL);

-- Name: delivery_operations_deploy_release; Type: INDEX; Schema: public; Owner: -

CREATE INDEX delivery_operations_deploy_release ON public.delivery_operations USING btree (tenant_id, release_id) WHERE (operation_kind = ANY (ARRAY['deploy'::text, 'promote'::text]));

-- Name: delivery_operations_members; Type: INDEX; Schema: public; Owner: -

CREATE INDEX delivery_operations_members ON public.delivery_operations USING btree (environment_uid, folded_into_operation_id) WHERE ((folded_into_operation_id IS NOT NULL) AND (state = 'pending'::text));

-- Name: delivery_operations_one_pending; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX delivery_operations_one_pending ON public.delivery_operations USING btree (environment_uid) WHERE ((state = 'pending'::text) AND (folded_into_operation_id IS NULL));

-- Name: idx_account_members_user_id; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_account_members_user_id ON public.account_members USING btree (user_id);

-- Name: idx_accounts_owner_id; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_accounts_owner_id ON public.accounts USING btree (owner_id);

-- Name: idx_app_scaling_config_lookup; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_app_scaling_config_lookup ON public.app_scaling_config USING btree (tenant_id, project_id, environment);

-- Name: idx_artifacts_author; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_artifacts_author ON public.artifacts USING btree (tenant_id, author_id, updated_at DESC);

-- Name: idx_audit_log_created_at_brin; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_audit_log_created_at_brin ON public.audit_log USING brin (created_at) WITH (pages_per_range='32');

-- Name: idx_builds_cell_status_created; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_builds_cell_status_created ON public.builds USING btree (cell_id, status, created_at);

-- Name: idx_builds_processing_since; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_builds_processing_since ON public.builds USING btree (processing_since) WHERE (processing_by IS NOT NULL);

-- Name: idx_builds_project_ref; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_builds_project_ref ON public.builds USING btree (project_ref, created_at DESC);

-- Name: idx_builds_tenant_commit; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_builds_tenant_commit ON public.builds USING btree (tenant_id, commit_sha);

-- Name: idx_builds_tenant_project; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_builds_tenant_project ON public.builds USING btree (tenant_id, project_id, created_at DESC);

-- Name: idx_cells_status_capacity; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_cells_status_capacity ON public.cells USING btree (status, capacity_tenants_max);

-- Name: idx_custom_domains_active_cname_check; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_custom_domains_active_cname_check ON public.custom_domains USING btree (last_cname_check) WHERE (status = 'active'::text);

-- Name: idx_custom_domains_domain; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX idx_custom_domains_domain ON public.custom_domains USING btree (domain);

-- Name: idx_custom_domains_ns_active; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_custom_domains_ns_active ON public.custom_domains USING btree (status) WHERE (status = 'ns_active'::text);

-- Name: idx_custom_domains_pending_ns; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_custom_domains_pending_ns ON public.custom_domains USING btree (cf_zone_status) WHERE (status = 'pending_ns'::text);

-- Name: idx_custom_domains_status; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_custom_domains_status ON public.custom_domains USING btree (status) WHERE (status = ANY (ARRAY['verified'::text, 'provisioning'::text, 'removing'::text]));

-- Name: idx_custom_domains_tenant_project_app_env; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_custom_domains_tenant_project_app_env ON public.custom_domains USING btree (tenant_id, project_name, app_name, environment);

-- Name: idx_delivery_commands_due; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_delivery_commands_due ON public.delivery_commands USING btree (cell_id, next_attempt_at) WHERE (state = 'pending'::text);

-- Name: idx_env_targets_last_replicas_ready_at; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_env_targets_last_replicas_ready_at ON public.environment_targets USING btree (last_replicas_ready_at DESC) WHERE (last_replicas_ready_at IS NOT NULL);

-- Name: idx_environment_demands_cell_admitted; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_environment_demands_cell_admitted ON public.environment_demands USING btree (cell_id, admitted_at);

-- Name: idx_environment_targets_kind; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_environment_targets_kind ON public.environment_targets USING btree (tenant_id, kind);

-- Name: idx_idempotency_expires; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_idempotency_expires ON public.idempotency_keys USING btree (expires_at);

-- Name: idx_launch_credit_grants_due; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_launch_credit_grants_due ON public.launch_credit_grants USING btree (expires_at) WHERE (status = 'granted'::text);

-- Name: idx_launch_credit_grants_pending; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_launch_credit_grants_pending ON public.launch_credit_grants USING btree (created_at) WHERE (status = 'pending'::text);

-- Name: idx_leader_generations_heartbeat; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_leader_generations_heartbeat ON public.leader_generations USING btree (heartbeat_at);

-- Name: idx_lens_alert_rules_enabled; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_lens_alert_rules_enabled ON public.lens_alert_rules USING btree (tenant_id) WHERE enabled;

-- Name: idx_lens_alert_rules_monitor; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_lens_alert_rules_monitor ON public.lens_alert_rules USING btree (monitor_id) WHERE (monitor_id IS NOT NULL);

-- Name: idx_lens_alert_rules_owner; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_lens_alert_rules_owner ON public.lens_alert_rules USING btree (tenant_id, subject);

-- Name: idx_lens_alert_rules_prompt; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_lens_alert_rules_prompt ON public.lens_alert_rules USING btree (prompt_name) WHERE (prompt_name IS NOT NULL);

-- Name: idx_lens_dashboards_tenant; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_lens_dashboards_tenant ON public.lens_dashboards USING btree (tenant_id);

-- Name: idx_lens_fired_alerts_rule_time; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_lens_fired_alerts_rule_time ON public.lens_fired_alerts USING btree (rule_id, tenant_id, fired_at DESC);

-- Name: idx_lens_saved_views_owner; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_lens_saved_views_owner ON public.lens_saved_views USING btree (tenant_id, subject);

-- Name: idx_loop_runtime_api_keys_account_id; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_loop_runtime_api_keys_account_id ON public.loop_runtime_api_keys USING btree (account_id);

-- Name: idx_loop_runtime_api_keys_bff_minted_expires; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_loop_runtime_api_keys_bff_minted_expires ON public.loop_runtime_api_keys USING btree (bff_minted, expires_at) WHERE (bff_minted = true);

-- Name: idx_loop_runtime_api_keys_key_hash; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX idx_loop_runtime_api_keys_key_hash ON public.loop_runtime_api_keys USING btree (key_hash);

-- Name: idx_loop_runtime_api_keys_tenant; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_loop_runtime_api_keys_tenant ON public.loop_runtime_api_keys USING btree (tenant_id, subject) WHERE (revoked_at IS NULL);

-- Name: idx_memory_exports_owner_active; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_memory_exports_owner_active ON public.memory_exports USING btree (tenant_id, subject, created_at DESC);

-- Name: idx_memory_webhook_deliveries_due; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_memory_webhook_deliveries_due ON public.memory_webhook_deliveries USING btree (next_attempt_at) WHERE (status = ANY (ARRAY['pending'::text, 'failed'::text]));

-- Name: idx_memory_webhook_deliveries_webhook; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_memory_webhook_deliveries_webhook ON public.memory_webhook_deliveries USING btree (webhook_id, created_at DESC);

-- Name: idx_memory_webhooks_owner; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_memory_webhooks_owner ON public.memory_webhooks USING btree (tenant_id, subject) WHERE (revoked_at IS NULL);

-- Name: idx_one_active_build_per_env; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX idx_one_active_build_per_env ON public.builds USING btree (tenant_id, project_id, environment) WHERE (status = ANY (ARRAY['QUEUED'::text, 'RUNNING'::text]));

-- Name: idx_pending_deletion_grace; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_pending_deletion_grace ON public.tenants_pending_deletion USING btree (grace_until) WHERE (grace_until IS NOT NULL);

-- Name: idx_platform_events_undrained; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_platform_events_undrained ON public.platform_events USING btree (id) WHERE (drained_at IS NULL);

-- Name: idx_preview_build; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_preview_build ON public.preview_environments USING btree (build_id) WHERE (build_id IS NOT NULL);

-- Name: idx_preview_cell_status_created; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_preview_cell_status_created ON public.preview_environments USING btree (cell_id, status, created_at);

-- Name: idx_preview_expires; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_preview_expires ON public.preview_environments USING btree (expires_at) WHERE ((deleted_at IS NULL) AND (status <> ALL (ARRAY['deleted'::text, 'deleting'::text])));

-- Name: idx_preview_slot_project; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_preview_slot_project ON public.preview_slot USING btree (project_id);

-- Name: idx_preview_tenant_status; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_preview_tenant_status ON public.preview_environments USING btree (tenant_id, status) WHERE (deleted_at IS NULL);

-- Name: idx_project_deletions_by_name; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_project_deletions_by_name ON public.project_deletions USING btree (tenant_id, project_name) WHERE (state = 'deleting'::text);

-- Name: idx_project_deletions_due; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_project_deletions_due ON public.project_deletions USING btree (next_attempt_at) WHERE (state = 'deleting'::text);

-- Name: idx_project_repos_installation; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_project_repos_installation ON public.project_repositories USING btree (installation_id);

-- Name: idx_project_repos_repo; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_project_repos_repo ON public.project_repositories USING btree (repo_full_name);

-- Name: idx_project_repos_tenant; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_project_repos_tenant ON public.project_repositories USING btree (tenant_id, project_name);

-- Name: idx_projects_tenant; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_projects_tenant ON public.projects USING btree (tenant_id);

-- Name: idx_registry_repository_deletions_due; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_registry_repository_deletions_due ON public.registry_repository_deletions USING btree (next_attempt_at) WHERE (deleted_at IS NULL);

-- Name: idx_release_app_attestations_release; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_release_app_attestations_release ON public.release_app_attestations USING btree (release_id);

-- Name: idx_release_app_attestations_sbom_pending; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_release_app_attestations_sbom_pending ON public.release_app_attestations USING btree (tenant_id, image_digest) WHERE (sbom_status = 'pending'::text);

-- Name: idx_release_app_attestations_signed; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_release_app_attestations_signed ON public.release_app_attestations USING btree (tenant_id, signed_at) WHERE (signed_at IS NOT NULL);

-- Name: idx_release_app_attestations_tenant; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_release_app_attestations_tenant ON public.release_app_attestations USING btree (tenant_id, created_at DESC);

-- Name: idx_releases_active_unique; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX idx_releases_active_unique ON public.releases USING btree (tenant_id, project_id, environment) WHERE (status = 'ACTIVE'::text);

-- Name: idx_releases_build_id; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_releases_build_id ON public.releases USING btree (build_id, created_at DESC);

-- Name: idx_releases_cell_status_created; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_releases_cell_status_created ON public.releases USING btree (cell_id, status, created_at);

-- Name: idx_releases_env; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_releases_env ON public.releases USING btree (tenant_id, project_id, environment, created_at DESC);

-- Name: idx_releases_pending; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_releases_pending ON public.releases USING btree (created_at) WHERE (status = 'PENDING'::text);

-- Name: idx_releases_processing_since; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_releases_processing_since ON public.releases USING btree (processing_since) WHERE (processing_by IS NOT NULL);

-- Name: idx_releases_project_ref; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_releases_project_ref ON public.releases USING btree (project_ref, environment, created_at DESC);

-- Name: idx_releases_status_active; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_releases_status_active ON public.releases USING btree (status) WHERE (status <> 'ARCHIVED'::text);

-- Name: idx_rollbacks_project; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_rollbacks_project ON public.rollbacks USING btree (tenant_id, project_id, created_at DESC);

-- Name: idx_rollbacks_project_ref; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_rollbacks_project_ref ON public.rollbacks USING btree (project_ref, created_at DESC);

-- Name: idx_scale_sync_queue_due; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_scale_sync_queue_due ON public.scale_sync_queue USING btree (next_attempt_at);

-- Name: idx_secrets_lookup; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_secrets_lookup ON public.secrets USING btree (tenant_id, project_id, environment, app);

-- Name: idx_secrets_tenant_project_env; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_secrets_tenant_project_env ON public.secrets USING btree (tenant_id, project_id, environment);

-- Name: idx_source_archives_digest; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_source_archives_digest ON public.source_archives USING btree (tenant_id, digest);

-- Name: idx_source_archives_object; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_source_archives_object ON public.source_archives USING btree (tenant_id, object_id) WHERE (object_id IS NOT NULL);

-- Name: idx_source_publications_created; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_source_publications_created ON public.source_publications USING btree (created_at);

-- Name: idx_source_publications_digest; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_source_publications_digest ON public.source_publications USING btree (tenant_id, digest);

-- Name: idx_source_uploads_ref; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_source_uploads_ref ON public.source_uploads USING btree (tenant_id, source_ref, id DESC);

-- Name: idx_sse_events_build; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_sse_events_build ON public.sse_events USING btree (build_id, id);

-- Name: idx_subscriptions_account_id; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_subscriptions_account_id ON public.subscriptions USING btree (account_id);

-- Name: idx_subscriptions_stripe_customer; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_subscriptions_stripe_customer ON public.subscriptions USING btree (stripe_customer_id);

-- Name: idx_subscriptions_tenant; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_subscriptions_tenant ON public.subscriptions USING btree (tenant_id);

-- Name: idx_team_invites_pending_email; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_team_invites_pending_email ON public.team_invites USING btree (email) WHERE (accepted_at IS NULL);

-- Name: idx_tenant_members_user; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_tenant_members_user ON public.tenant_members USING btree (user_id);

-- Name: idx_tenants_account_id; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_tenants_account_id ON public.tenants USING btree (account_id);

-- Name: idx_tenants_cell_id; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_tenants_cell_id ON public.tenants USING btree (cell_id);

-- Name: idx_tenants_slug; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX idx_tenants_slug ON public.tenants USING btree (slug);

-- Name: idx_tombstones_anonymization; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_tombstones_anonymization ON public.tenant_tombstones USING btree (deleted_at) WHERE (anonymized_at IS NULL);

-- Name: idx_usage_tenant_metric_period; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX idx_usage_tenant_metric_period ON public.usage_records USING btree (tenant_id, metric, period_start);

-- Name: idx_user_identity_map_user_id; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX idx_user_identity_map_user_id ON public.user_identity_map USING btree (user_id);

-- Name: idx_users_active_tenant_id; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_users_active_tenant_id ON public.users USING btree (active_tenant_id) WHERE (active_tenant_id IS NOT NULL);

-- Name: idx_users_email; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_users_email ON public.users USING btree (email);

-- Name: idx_users_email_unique; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX idx_users_email_unique ON public.users USING btree (email);

-- Name: idx_users_github_id_unique; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX idx_users_github_id_unique ON public.users USING btree (github_id) WHERE (github_id IS NOT NULL);

-- Name: idx_users_username_unique; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX idx_users_username_unique ON public.users USING btree (username);

-- Name: idx_webhook_deliveries_completed; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_webhook_deliveries_completed ON public.github_webhook_deliveries USING btree (completed_at) WHERE (state = ANY (ARRAY['completed'::text, 'superseded'::text]));

-- Name: idx_webhook_deliveries_due; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_webhook_deliveries_due ON public.github_webhook_deliveries USING btree (next_attempt_at) WHERE (state = 'pending'::text);

-- Name: idx_webhook_deliveries_received; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_webhook_deliveries_received ON public.github_webhook_deliveries USING btree (received_at);

-- Name: idx_webhook_deliveries_subject; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_webhook_deliveries_subject ON public.github_webhook_deliveries USING btree (subject, seq) WHERE (subject IS NOT NULL);

-- Name: idx_webhook_events_type; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_webhook_events_type ON public.webhook_events USING btree (event_type);

-- Name: idx_work_queue_dequeue; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_work_queue_dequeue ON public.work_queue USING btree (queue, status, created_at) WHERE (status = 'pending'::text);

-- Name: idx_work_queue_stale; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_work_queue_stale ON public.work_queue USING btree (status, claimed_at) WHERE (status = 'processing'::text);

-- Name: idx_workflow_runs_awaiting; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_workflow_runs_awaiting ON public.workflow_runs USING btree (run_id) WHERE (state = 'AwaitingOutput'::text);

-- Name: idx_workflow_runs_cell_due; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_workflow_runs_cell_due ON public.workflow_runs USING btree (cell_id) WHERE (cell_acked_generation < cell_generation);

-- Name: idx_workflow_runs_holding; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_workflow_runs_holding ON public.workflow_runs USING btree (tenant_id) WHERE (reservation_released_at IS NULL);

-- Name: idx_workspace_webhook_deliveries_due; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_workspace_webhook_deliveries_due ON public.workspace_webhook_deliveries USING btree (next_attempt_at) WHERE (status = ANY (ARRAY['pending'::text, 'failed'::text]));

-- Name: idx_workspace_webhook_deliveries_lease; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_workspace_webhook_deliveries_lease ON public.workspace_webhook_deliveries USING btree (claimed_at) WHERE (status = 'delivering'::text);

-- Name: idx_workspace_webhook_deliveries_webhook; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_workspace_webhook_deliveries_webhook ON public.workspace_webhook_deliveries USING btree (webhook_id, created_at DESC);

-- Name: idx_workspace_webhooks_owner; Type: INDEX; Schema: public; Owner: -

CREATE INDEX idx_workspace_webhooks_owner ON public.workspace_webhooks USING btree (tenant_id, subject) WHERE (revoked_at IS NULL);

-- Name: rollbacks_operation_id; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX rollbacks_operation_id ON public.rollbacks USING btree (operation_id) WHERE (operation_id IS NOT NULL);

-- Name: rollbacks_to_count; Type: INDEX; Schema: public; Owner: -

CREATE INDEX rollbacks_to_count ON public.rollbacks USING btree (finished_at, id) WHERE ((operation_id IS NOT NULL) AND (counted_at IS NULL) AND (status <> 'IN_PROGRESS'::text));

-- Name: storage_objects_tenant_prefix; Type: INDEX; Schema: public; Owner: -

CREATE INDEX storage_objects_tenant_prefix ON public.storage_objects USING btree (tenant_id, name text_pattern_ops);

-- Name: storage_objects_tenant_usage; Type: INDEX; Schema: public; Owner: -

CREATE INDEX storage_objects_tenant_usage ON public.storage_objects USING btree (tenant_id) INCLUDE (size_bytes);

-- Name: uniq_preview_active_per_pr; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX uniq_preview_active_per_pr ON public.preview_environments USING btree (tenant_id, project_id, pr_number) WHERE (deleted_at IS NULL);

-- Name: uq_delivery_commands_pending; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX uq_delivery_commands_pending ON public.delivery_commands USING btree (environment_uid, cell_id) WHERE (state = 'pending'::text);

-- Name: uq_delivery_environments_live; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX uq_delivery_environments_live ON public.delivery_environments USING btree (tenant_id, project_id, environment) WHERE (deleted_at IS NULL);

-- Name: uq_lens_fired_alerts_transition; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX uq_lens_fired_alerts_transition ON public.lens_fired_alerts USING btree (rule_id, transition_id);

-- Name: uq_project_deletions_active; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX uq_project_deletions_active ON public.project_deletions USING btree (tenant_id, project_id, environment) WHERE (state = 'deleting'::text);

-- Name: uq_team_invites_pending; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX uq_team_invites_pending ON public.team_invites USING btree (tenant_id, email) WHERE (accepted_at IS NULL);

-- Name: uq_workflow_runs_open; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX uq_workflow_runs_open ON public.workflow_runs USING btree (workflow_id) WHERE (state <> ALL (ARRAY['Succeeded'::text, 'Failed'::text, 'Cancelled'::text]));

-- Name: uq_workflow_runs_request; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX uq_workflow_runs_request ON public.workflow_runs USING btree (environment_uid, operation_id, component) WHERE (operation_id IS NOT NULL);

-- Name: uq_workflow_runs_success; Type: INDEX; Schema: public; Owner: -

CREATE UNIQUE INDEX uq_workflow_runs_success ON public.workflow_runs USING btree (workflow_id, stage) WHERE (state = 'Succeeded'::text);

-- Name: accounts accounts_add_owner_member; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER accounts_add_owner_member AFTER INSERT ON public.accounts FOR EACH ROW EXECUTE FUNCTION public.account_members_add_owner();

-- Name: custom_domains custom_domains_notify_work; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER custom_domains_notify_work AFTER INSERT OR UPDATE OF status ON public.custom_domains FOR EACH ROW EXECUTE FUNCTION public.custom_domains_notify_work();

-- Name: delivery_activation_effects delivery_activation_effects_of_a_succeeded_deploy; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER delivery_activation_effects_of_a_succeeded_deploy BEFORE INSERT ON public.delivery_activation_effects FOR EACH ROW EXECUTE FUNCTION public.delivery_activation_effects_of_a_succeeded_deploy();

-- Name: delivery_commands delivery_commands_guard; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER delivery_commands_guard BEFORE UPDATE ON public.delivery_commands FOR EACH ROW EXECUTE FUNCTION public.delivery_commands_guard();

-- Name: delivery_commands delivery_commands_restore_fence; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER delivery_commands_restore_fence BEFORE INSERT ON public.delivery_commands FOR EACH ROW EXECUTE FUNCTION public.delivery_commands_restore_fence();

-- Name: delivery_commands delivery_commands_retirement_not_failed; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER delivery_commands_retirement_not_failed BEFORE UPDATE OF state ON public.delivery_commands FOR EACH ROW WHEN (((new.kind = 'retire'::text) AND (new.state = 'failed'::text) AND (old.state <> 'failed'::text))) EXECUTE FUNCTION public.delivery_commands_retirement_not_failed();

-- Name: workflow_runs delivery_deletion_blocks_workflow_runs; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER delivery_deletion_blocks_workflow_runs BEFORE INSERT ON public.workflow_runs FOR EACH ROW EXECUTE FUNCTION public.delivery_deletion_blocks_workflow_runs();

-- Name: delivery_environments delivery_environments_active_guard; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER delivery_environments_active_guard BEFORE UPDATE OF active_revision, deleted_at ON public.delivery_environments FOR EACH ROW EXECUTE FUNCTION public.delivery_environments_active_guard();

-- Name: delivery_environments delivery_environments_guard; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER delivery_environments_guard BEFORE UPDATE ON public.delivery_environments FOR EACH ROW EXECUTE FUNCTION public.delivery_environments_guard();

-- Name: delivery_operations delivery_operations_after_deletion; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER delivery_operations_after_deletion BEFORE INSERT ON public.delivery_operations FOR EACH ROW EXECUTE FUNCTION public.delivery_operations_after_deletion();

-- Name: delivery_operations delivery_operations_guard; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER delivery_operations_guard BEFORE UPDATE ON public.delivery_operations FOR EACH ROW EXECUTE FUNCTION public.delivery_operations_guard();

-- Name: delivery_operations delivery_operations_name_a_release; Type: TRIGGER; Schema: public; Owner: -

CREATE CONSTRAINT TRIGGER delivery_operations_name_a_release AFTER INSERT ON public.delivery_operations DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.delivery_operations_name_a_release();

-- Name: delivery_revisions delivery_revisions_after_deletion; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER delivery_revisions_after_deletion BEFORE INSERT ON public.delivery_revisions FOR EACH ROW EXECUTE FUNCTION public.delivery_revisions_after_deletion();

-- Name: delivery_revisions delivery_revisions_operation_guard; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER delivery_revisions_operation_guard BEFORE INSERT ON public.delivery_revisions FOR EACH ROW EXECUTE FUNCTION public.delivery_revisions_operation_guard();

-- Name: platform_events platform_events_event_id; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER platform_events_event_id BEFORE INSERT OR UPDATE OF id, payload ON public.platform_events FOR EACH ROW EXECUTE FUNCTION public.platform_events_stamp_event_id();

-- Name: releases releases_attestation_url_audit; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER releases_attestation_url_audit AFTER INSERT ON public.releases FOR EACH ROW EXECUTE FUNCTION public.audit_attestation_url_set();

-- Name: releases releases_attestation_url_immutable; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER releases_attestation_url_immutable BEFORE UPDATE ON public.releases FOR EACH ROW EXECUTE FUNCTION public.reject_attestation_url_mutation();

-- Name: subscriptions subscriptions_derive_delinquent_since; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER subscriptions_derive_delinquent_since BEFORE INSERT OR UPDATE ON public.subscriptions FOR EACH ROW EXECUTE FUNCTION public.subscriptions_derive_delinquent_since();

-- Name: subscriptions subscriptions_notify_standing; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER subscriptions_notify_standing AFTER INSERT OR UPDATE OF status, plan ON public.subscriptions FOR EACH ROW EXECUTE FUNCTION public.subscriptions_notify_standing();

-- Name: audit_log trg_audit_log_immutable; Type: TRIGGER; Schema: public; Owner: -

CREATE CONSTRAINT TRIGGER trg_audit_log_immutable AFTER DELETE OR UPDATE ON public.audit_log DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.audit_log_prevent_mutation();

-- Name: builds trg_builds_populate_cell_id; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER trg_builds_populate_cell_id BEFORE INSERT ON public.builds FOR EACH ROW EXECUTE FUNCTION public.populate_cell_id_from_tenant();

-- Name: cells trg_cells_set_updated_at; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER trg_cells_set_updated_at BEFORE UPDATE ON public.cells FOR EACH ROW EXECUTE FUNCTION public.set_cells_updated_at();

-- Name: preview_environments trg_preview_environments_audit; Type: TRIGGER; Schema: public; Owner: -

CREATE CONSTRAINT TRIGGER trg_preview_environments_audit AFTER INSERT OR DELETE OR UPDATE ON public.preview_environments DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.audit_sensitive_mutation();

-- Name: preview_environments trg_preview_environments_updated_at; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER trg_preview_environments_updated_at BEFORE UPDATE ON public.preview_environments FOR EACH ROW EXECUTE FUNCTION public.preview_environments_set_updated_at();

-- Name: preview_environments trg_preview_populate_cell_id; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER trg_preview_populate_cell_id BEFORE INSERT ON public.preview_environments FOR EACH ROW EXECUTE FUNCTION public.populate_cell_id_from_tenant();

-- Name: release_app_attestations trg_release_app_attestations_populate_cell_id; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER trg_release_app_attestations_populate_cell_id BEFORE INSERT ON public.release_app_attestations FOR EACH ROW EXECUTE FUNCTION public.populate_cell_id_from_tenant();

-- Name: release_app_attestations trg_release_app_attestations_updated_at; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER trg_release_app_attestations_updated_at BEFORE UPDATE ON public.release_app_attestations FOR EACH ROW EXECUTE FUNCTION public.release_app_attestations_set_updated_at();

-- Name: releases trg_releases_populate_cell_id; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER trg_releases_populate_cell_id BEFORE INSERT ON public.releases FOR EACH ROW EXECUTE FUNCTION public.populate_cell_id_from_tenant();

-- Name: secrets trg_secrets_audit; Type: TRIGGER; Schema: public; Owner: -

CREATE CONSTRAINT TRIGGER trg_secrets_audit AFTER INSERT OR DELETE OR UPDATE ON public.secrets DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.audit_sensitive_mutation();

-- Name: tenant_members trg_tenant_members_audit; Type: TRIGGER; Schema: public; Owner: -

CREATE CONSTRAINT TRIGGER trg_tenant_members_audit AFTER INSERT OR DELETE OR UPDATE ON public.tenant_members DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.audit_sensitive_mutation();

-- Name: workflow_run_intents workflow_run_intents_immutable; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER workflow_run_intents_immutable BEFORE DELETE OR UPDATE ON public.workflow_run_intents FOR EACH ROW EXECUTE FUNCTION public.workflow_immutable_guard();

-- Name: workflow_run_outputs workflow_run_outputs_immutable; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER workflow_run_outputs_immutable BEFORE DELETE OR UPDATE ON public.workflow_run_outputs FOR EACH ROW EXECUTE FUNCTION public.workflow_immutable_guard();

-- Name: workflow_run_pods workflow_run_pods_immutable; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER workflow_run_pods_immutable BEFORE DELETE OR UPDATE ON public.workflow_run_pods FOR EACH ROW EXECUTE FUNCTION public.workflow_immutable_guard();

-- Name: workflow_runs workflow_runs_guard; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER workflow_runs_guard BEFORE UPDATE ON public.workflow_runs FOR EACH ROW EXECUTE FUNCTION public.workflow_runs_guard();

-- Name: workflow_stages workflow_stages_immutable; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER workflow_stages_immutable BEFORE DELETE OR UPDATE ON public.workflow_stages FOR EACH ROW EXECUTE FUNCTION public.workflow_immutable_guard();

-- Name: workflows workflows_immutable; Type: TRIGGER; Schema: public; Owner: -

CREATE TRIGGER workflows_immutable BEFORE DELETE OR UPDATE ON public.workflows FOR EACH ROW EXECUTE FUNCTION public.workflow_immutable_guard();

-- Name: account_limit_overrides account_limit_overrides_account_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.account_limit_overrides
    ADD CONSTRAINT account_limit_overrides_account_id_fkey FOREIGN KEY (account_id) REFERENCES public.accounts(id) ON DELETE CASCADE;

-- Name: account_members account_members_account_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.account_members
    ADD CONSTRAINT account_members_account_id_fkey FOREIGN KEY (account_id) REFERENCES public.accounts(id) ON DELETE CASCADE;

-- Name: account_members account_members_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.account_members
    ADD CONSTRAINT account_members_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE;

-- Name: accounts accounts_owner_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.accounts
    ADD CONSTRAINT accounts_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES public.users(id) ON DELETE RESTRICT;

-- Name: artifact_invites artifact_invites_artifact_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.artifact_invites
    ADD CONSTRAINT artifact_invites_artifact_id_fkey FOREIGN KEY (artifact_id) REFERENCES public.artifacts(id) ON DELETE CASCADE;

-- Name: artifact_invites artifact_invites_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.artifact_invites
    ADD CONSTRAINT artifact_invites_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: artifacts artifacts_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.artifacts
    ADD CONSTRAINT artifacts_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: builds builds_project_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.builds
    ADD CONSTRAINT builds_project_ref_fkey FOREIGN KEY (project_ref) REFERENCES public.projects(id) ON DELETE SET NULL;

-- Name: cost_counters cost_counters_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.cost_counters
    ADD CONSTRAINT cost_counters_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: custom_domains custom_domains_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.custom_domains
    ADD CONSTRAINT custom_domains_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;

-- Name: delivery_activation_effects delivery_activation_effects_environment_uid_operation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_activation_effects
    ADD CONSTRAINT delivery_activation_effects_environment_uid_operation_id_fkey FOREIGN KEY (environment_uid, operation_id) REFERENCES public.delivery_operations(environment_uid, operation_id) ON DELETE CASCADE;

-- Name: delivery_cell_observation_sessions delivery_cell_observation_sessions_cell_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_cell_observation_sessions
    ADD CONSTRAINT delivery_cell_observation_sessions_cell_id_fkey FOREIGN KEY (cell_id) REFERENCES public.cells(cell_id) ON DELETE RESTRICT;

-- Name: delivery_cell_observations delivery_cell_observations_cell_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_cell_observations
    ADD CONSTRAINT delivery_cell_observations_cell_id_fkey FOREIGN KEY (cell_id) REFERENCES public.cells(cell_id) ON DELETE RESTRICT;

-- Name: delivery_cell_states delivery_cell_states_cell_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_cell_states
    ADD CONSTRAINT delivery_cell_states_cell_id_fkey FOREIGN KEY (cell_id) REFERENCES public.cells(cell_id) ON DELETE RESTRICT;

-- Name: delivery_cell_states delivery_cell_states_environment; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_cell_states
    ADD CONSTRAINT delivery_cell_states_environment FOREIGN KEY (environment_uid, tenant_id) REFERENCES public.delivery_environments(environment_uid, tenant_id) ON DELETE RESTRICT;

-- Name: delivery_certification_requests delivery_certification_requests_environment; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_certification_requests
    ADD CONSTRAINT delivery_certification_requests_environment FOREIGN KEY (environment_uid, tenant_id) REFERENCES public.delivery_environments(environment_uid, tenant_id) ON DELETE RESTRICT;

-- Name: delivery_certification_requests delivery_certification_requests_operation; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_certification_requests
    ADD CONSTRAINT delivery_certification_requests_operation FOREIGN KEY (environment_uid, operation_id) REFERENCES public.delivery_revisions(environment_uid, operation_id) ON DELETE RESTRICT;

-- Name: delivery_certification_requests delivery_certification_requests_revision; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_certification_requests
    ADD CONSTRAINT delivery_certification_requests_revision FOREIGN KEY (environment_uid, revision) REFERENCES public.delivery_revisions(environment_uid, revision) ON DELETE RESTRICT;

-- Name: delivery_commands delivery_commands_cell_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_commands
    ADD CONSTRAINT delivery_commands_cell_id_fkey FOREIGN KEY (cell_id) REFERENCES public.cells(cell_id) ON DELETE RESTRICT;

-- Name: delivery_commands delivery_commands_revision; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_commands
    ADD CONSTRAINT delivery_commands_revision FOREIGN KEY (environment_uid, revision, tenant_id, placement_epoch, revision_cell_id, snapshot_digest) REFERENCES public.delivery_revisions(environment_uid, revision, tenant_id, placement_epoch, cell_id, snapshot_digest) ON DELETE RESTRICT;

-- Name: delivery_deletion_cells delivery_deletion_cells_cell_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_deletion_cells
    ADD CONSTRAINT delivery_deletion_cells_cell_id_fkey FOREIGN KEY (cell_id) REFERENCES public.cells(cell_id) ON DELETE RESTRICT;

-- Name: delivery_deletion_cells delivery_deletion_cells_environment_uid_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_deletion_cells
    ADD CONSTRAINT delivery_deletion_cells_environment_uid_fkey FOREIGN KEY (environment_uid) REFERENCES public.delivery_deletions(environment_uid) ON DELETE RESTRICT;

-- Name: delivery_deletions delivery_deletions_environment; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_deletions
    ADD CONSTRAINT delivery_deletions_environment FOREIGN KEY (environment_uid, tenant_id) REFERENCES public.delivery_environments(environment_uid, tenant_id) ON DELETE RESTRICT;

-- Name: delivery_deletions delivery_deletions_revision; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_deletions
    ADD CONSTRAINT delivery_deletions_revision FOREIGN KEY (environment_uid, revision, operation_id) REFERENCES public.delivery_revisions(environment_uid, revision, operation_id) ON DELETE RESTRICT;

-- Name: delivery_environments delivery_environments_active_revision; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_environments
    ADD CONSTRAINT delivery_environments_active_revision FOREIGN KEY (environment_uid, active_revision) REFERENCES public.delivery_revisions(environment_uid, revision) ON DELETE RESTRICT;

-- Name: delivery_environments delivery_environments_cell_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_environments
    ADD CONSTRAINT delivery_environments_cell_id_fkey FOREIGN KEY (cell_id) REFERENCES public.cells(cell_id) ON DELETE RESTRICT;

-- Name: delivery_operations delivery_operations_environment; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_operations
    ADD CONSTRAINT delivery_operations_environment FOREIGN KEY (environment_uid, tenant_id) REFERENCES public.delivery_environments(environment_uid, tenant_id) ON DELETE RESTRICT;

-- Name: delivery_operations delivery_operations_folded_into; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_operations
    ADD CONSTRAINT delivery_operations_folded_into FOREIGN KEY (environment_uid, folded_into_operation_id) REFERENCES public.delivery_operations(environment_uid, operation_id) ON DELETE RESTRICT DEFERRABLE INITIALLY DEFERRED;

-- Name: delivery_operations delivery_operations_revision; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_operations
    ADD CONSTRAINT delivery_operations_revision FOREIGN KEY (environment_uid, revision, operation_id) REFERENCES public.delivery_revisions(environment_uid, revision, operation_id) ON DELETE RESTRICT;

-- Name: delivery_operations delivery_operations_source; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_operations
    ADD CONSTRAINT delivery_operations_source FOREIGN KEY (source_environment_uid, tenant_id) REFERENCES public.delivery_environments(environment_uid, tenant_id) ON DELETE RESTRICT;

-- Name: delivery_retired_uids delivery_retired_uids_cell_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_retired_uids
    ADD CONSTRAINT delivery_retired_uids_cell_id_fkey FOREIGN KEY (cell_id) REFERENCES public.cells(cell_id) ON DELETE RESTRICT;

-- Name: delivery_retired_uids delivery_retired_uids_environment; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_retired_uids
    ADD CONSTRAINT delivery_retired_uids_environment FOREIGN KEY (environment_uid, tenant_id) REFERENCES public.delivery_environments(environment_uid, tenant_id) ON DELETE RESTRICT;

-- Name: delivery_revisions delivery_revisions_environment; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.delivery_revisions
    ADD CONSTRAINT delivery_revisions_environment FOREIGN KEY (environment_uid, tenant_id) REFERENCES public.delivery_environments(environment_uid, tenant_id) ON DELETE RESTRICT;

-- Name: environment_demands environment_demands_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.environment_demands
    ADD CONSTRAINT environment_demands_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: environment_targets environment_targets_active_release_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.environment_targets
    ADD CONSTRAINT environment_targets_active_release_id_fkey FOREIGN KEY (active_release_id) REFERENCES public.releases(id) ON DELETE RESTRICT;

-- Name: environment_targets environment_targets_desired_release_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.environment_targets
    ADD CONSTRAINT environment_targets_desired_release_id_fkey FOREIGN KEY (desired_release_id) REFERENCES public.releases(id) ON DELETE RESTRICT;

-- Name: github_installations github_installations_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.github_installations
    ADD CONSTRAINT github_installations_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE SET NULL;

-- Name: lens_alert_rules lens_alert_rules_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.lens_alert_rules
    ADD CONSTRAINT lens_alert_rules_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: lens_alert_rules lens_alert_rules_webhook_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.lens_alert_rules
    ADD CONSTRAINT lens_alert_rules_webhook_id_fkey FOREIGN KEY (webhook_id) REFERENCES public.workspace_webhooks(id) ON DELETE CASCADE;

-- Name: lens_dashboards lens_dashboards_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.lens_dashboards
    ADD CONSTRAINT lens_dashboards_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: lens_fired_alerts lens_fired_alerts_rule_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.lens_fired_alerts
    ADD CONSTRAINT lens_fired_alerts_rule_id_fkey FOREIGN KEY (rule_id) REFERENCES public.lens_alert_rules(id) ON DELETE CASCADE;

-- Name: lens_fired_alerts lens_fired_alerts_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.lens_fired_alerts
    ADD CONSTRAINT lens_fired_alerts_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: lens_saved_views lens_saved_views_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.lens_saved_views
    ADD CONSTRAINT lens_saved_views_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: loop_runtime_api_keys loop_runtime_api_keys_account_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.loop_runtime_api_keys
    ADD CONSTRAINT loop_runtime_api_keys_account_id_fkey FOREIGN KEY (account_id) REFERENCES public.accounts(id) ON DELETE CASCADE;

-- Name: loop_runtime_api_keys loop_runtime_api_keys_rotated_from_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.loop_runtime_api_keys
    ADD CONSTRAINT loop_runtime_api_keys_rotated_from_fkey FOREIGN KEY (rotated_from) REFERENCES public.loop_runtime_api_keys(id) ON DELETE SET NULL;

-- Name: loop_runtime_api_keys loop_runtime_api_keys_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.loop_runtime_api_keys
    ADD CONSTRAINT loop_runtime_api_keys_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: memory_exports memory_exports_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.memory_exports
    ADD CONSTRAINT memory_exports_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: memory_webhook_deliveries memory_webhook_deliveries_webhook_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.memory_webhook_deliveries
    ADD CONSTRAINT memory_webhook_deliveries_webhook_id_fkey FOREIGN KEY (webhook_id) REFERENCES public.memory_webhooks(id) ON DELETE CASCADE;

-- Name: memory_webhooks memory_webhooks_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.memory_webhooks
    ADD CONSTRAINT memory_webhooks_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: platform_events platform_events_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.platform_events
    ADD CONSTRAINT platform_events_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: preview_environments preview_environments_build_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.preview_environments
    ADD CONSTRAINT preview_environments_build_id_fkey FOREIGN KEY (build_id) REFERENCES public.builds(id) ON DELETE SET NULL;

-- Name: preview_environments preview_environments_release_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.preview_environments
    ADD CONSTRAINT preview_environments_release_id_fkey FOREIGN KEY (release_id) REFERENCES public.releases(id) ON DELETE SET NULL;

-- Name: preview_environments preview_environments_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.preview_environments
    ADD CONSTRAINT preview_environments_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: preview_slot preview_slot_active_release_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.preview_slot
    ADD CONSTRAINT preview_slot_active_release_id_fkey FOREIGN KEY (active_release_id) REFERENCES public.releases(id) ON DELETE SET NULL;

-- Name: project_deletions project_deletions_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.project_deletions
    ADD CONSTRAINT project_deletions_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: project_repositories project_repositories_installation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.project_repositories
    ADD CONSTRAINT project_repositories_installation_id_fkey FOREIGN KEY (installation_id) REFERENCES public.github_installations(id) ON DELETE RESTRICT;

-- Name: project_repositories project_repositories_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.project_repositories
    ADD CONSTRAINT project_repositories_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: projects projects_created_by_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.projects
    ADD CONSTRAINT projects_created_by_fkey FOREIGN KEY (created_by) REFERENCES public.users(id) ON DELETE RESTRICT;

-- Name: projects projects_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.projects
    ADD CONSTRAINT projects_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;

-- Name: release_app_attestations release_app_attestations_release_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.release_app_attestations
    ADD CONSTRAINT release_app_attestations_release_id_fkey FOREIGN KEY (release_id) REFERENCES public.releases(id) ON DELETE CASCADE;

-- Name: releases releases_build_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.releases
    ADD CONSTRAINT releases_build_id_fkey FOREIGN KEY (build_id) REFERENCES public.builds(id) ON DELETE RESTRICT;

-- Name: releases releases_project_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.releases
    ADD CONSTRAINT releases_project_ref_fkey FOREIGN KEY (project_ref) REFERENCES public.projects(id) ON DELETE SET NULL;

-- Name: rollbacks rollbacks_project_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.rollbacks
    ADD CONSTRAINT rollbacks_project_ref_fkey FOREIGN KEY (project_ref) REFERENCES public.projects(id) ON DELETE SET NULL;

-- Name: rollbacks rollbacks_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.rollbacks
    ADD CONSTRAINT rollbacks_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: scale_sync_queue scale_sync_queue_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.scale_sync_queue
    ADD CONSTRAINT scale_sync_queue_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: source_archives source_archives_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.source_archives
    ADD CONSTRAINT source_archives_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: source_publications source_publications_tenant_id_source_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.source_publications
    ADD CONSTRAINT source_publications_tenant_id_source_ref_fkey FOREIGN KEY (tenant_id, source_ref) REFERENCES public.source_archives(tenant_id, source_ref) ON DELETE CASCADE;

-- Name: source_uploads source_uploads_tenant_id_source_ref_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.source_uploads
    ADD CONSTRAINT source_uploads_tenant_id_source_ref_fkey FOREIGN KEY (tenant_id, source_ref) REFERENCES public.source_archives(tenant_id, source_ref) ON DELETE CASCADE;

-- Name: subscriptions subscriptions_account_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.subscriptions
    ADD CONSTRAINT subscriptions_account_id_fkey FOREIGN KEY (account_id) REFERENCES public.accounts(id) ON DELETE CASCADE;

-- Name: subscriptions subscriptions_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.subscriptions
    ADD CONSTRAINT subscriptions_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;

-- Name: team_invites team_invites_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.team_invites
    ADD CONSTRAINT team_invites_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: tenant_members tenant_members_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.tenant_members
    ADD CONSTRAINT tenant_members_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: tenant_members tenant_members_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.tenant_members
    ADD CONSTRAINT tenant_members_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE;

-- Name: tenants tenants_account_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.tenants
    ADD CONSTRAINT tenants_account_id_fkey FOREIGN KEY (account_id) REFERENCES public.accounts(id) ON DELETE RESTRICT;

-- Name: tenants tenants_owner_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.tenants
    ADD CONSTRAINT tenants_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES public.users(id) ON DELETE RESTRICT;

-- Name: tenants_pending_deletion tenants_pending_deletion_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.tenants_pending_deletion
    ADD CONSTRAINT tenants_pending_deletion_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: usage_records usage_records_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.usage_records
    ADD CONSTRAINT usage_records_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE RESTRICT;

-- Name: user_identity_map user_identity_map_user_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.user_identity_map
    ADD CONSTRAINT user_identity_map_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE;

-- Name: users users_active_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.users
    ADD CONSTRAINT users_active_tenant_id_fkey FOREIGN KEY (active_tenant_id) REFERENCES public.tenants(id) ON DELETE SET NULL;

-- Name: workflow_run_intents workflow_run_intents_pod; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_run_intents
    ADD CONSTRAINT workflow_run_intents_pod FOREIGN KEY (run_id, pod_uid) REFERENCES public.workflow_run_pods(run_id, pod_uid) ON DELETE RESTRICT;

-- Name: workflow_run_outputs workflow_run_outputs_intent; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_run_outputs
    ADD CONSTRAINT workflow_run_outputs_intent FOREIGN KEY (run_id, pod_uid) REFERENCES public.workflow_run_intents(run_id, pod_uid) ON DELETE RESTRICT;

-- Name: workflow_run_pods workflow_run_pods_run; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_run_pods
    ADD CONSTRAINT workflow_run_pods_run FOREIGN KEY (run_id, tenant_id) REFERENCES public.workflow_runs(run_id, tenant_id) ON DELETE RESTRICT;

-- Name: workflow_run_report_arrivals workflow_run_report_arrivals_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_run_report_arrivals
    ADD CONSTRAINT workflow_run_report_arrivals_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.workflow_runs(run_id) ON DELETE RESTRICT;

-- Name: workflow_run_reports_used workflow_run_reports_used_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_run_reports_used
    ADD CONSTRAINT workflow_run_reports_used_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.workflow_runs(run_id) ON DELETE RESTRICT;

-- Name: workflow_runs workflow_runs_cell_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_runs
    ADD CONSTRAINT workflow_runs_cell_id_fkey FOREIGN KEY (cell_id) REFERENCES public.cells(cell_id) ON DELETE RESTRICT;

-- Name: workflow_runs workflow_runs_input_output; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_runs
    ADD CONSTRAINT workflow_runs_input_output FOREIGN KEY (input_output_id) REFERENCES public.workflow_run_outputs(output_id) ON DELETE RESTRICT;

-- Name: workflow_runs workflow_runs_previous_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_runs
    ADD CONSTRAINT workflow_runs_previous_run_id_fkey FOREIGN KEY (previous_run_id) REFERENCES public.workflow_runs(run_id) ON DELETE RESTRICT;

-- Name: workflow_runs workflow_runs_stage; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_runs
    ADD CONSTRAINT workflow_runs_stage FOREIGN KEY (workflow_id, stage) REFERENCES public.workflow_stages(workflow_id, stage) ON DELETE RESTRICT;

-- Name: workflow_runs workflow_runs_winner_output; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_runs
    ADD CONSTRAINT workflow_runs_winner_output FOREIGN KEY (winner_output_id) REFERENCES public.workflow_run_outputs(output_id) ON DELETE RESTRICT;

-- Name: workflow_runs workflow_runs_workflow; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_runs
    ADD CONSTRAINT workflow_runs_workflow FOREIGN KEY (workflow_id, tenant_id) REFERENCES public.workflows(workflow_id, tenant_id) ON DELETE RESTRICT;

-- Name: workflow_stages workflow_stages_workflow; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflow_stages
    ADD CONSTRAINT workflow_stages_workflow FOREIGN KEY (workflow_id, tenant_id) REFERENCES public.workflows(workflow_id, tenant_id) ON DELETE RESTRICT;

-- Name: workflows workflows_cell_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflows
    ADD CONSTRAINT workflows_cell_id_fkey FOREIGN KEY (cell_id) REFERENCES public.cells(cell_id) ON DELETE RESTRICT;

-- Name: workflows workflows_environment; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflows
    ADD CONSTRAINT workflows_environment FOREIGN KEY (environment_uid, tenant_id) REFERENCES public.delivery_environments(environment_uid, tenant_id) ON DELETE RESTRICT;

-- Name: workflows workflows_revision; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workflows
    ADD CONSTRAINT workflows_revision FOREIGN KEY (environment_uid, revision) REFERENCES public.delivery_revisions(environment_uid, revision) ON DELETE RESTRICT;

-- Name: workspace_webhook_deliveries workspace_webhook_deliveries_webhook_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workspace_webhook_deliveries
    ADD CONSTRAINT workspace_webhook_deliveries_webhook_id_fkey FOREIGN KEY (webhook_id) REFERENCES public.workspace_webhooks(id) ON DELETE CASCADE;

-- Name: workspace_webhooks workspace_webhooks_tenant_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -

ALTER TABLE ONLY public.workspace_webhooks
    ADD CONSTRAINT workspace_webhooks_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenants(id) ON DELETE CASCADE;

-- Name: app_scaling_config; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.app_scaling_config ENABLE ROW LEVEL SECURITY;

-- Name: app_scaling_config app_scaling_config_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY app_scaling_config_cloud_cross_tenant ON public.app_scaling_config TO loop_console USING (true) WITH CHECK (true);

-- Name: app_scaling_config app_scaling_config_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY app_scaling_config_tenant_isolation ON public.app_scaling_config USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: app_scaling_config app_scaling_config_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY app_scaling_config_worker_cross_tenant ON public.app_scaling_config TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: artifact_invites; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.artifact_invites ENABLE ROW LEVEL SECURITY;

-- Name: artifact_invites artifact_invites_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY artifact_invites_tenant_isolation ON public.artifact_invites USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: artifact_invites artifact_invites_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY artifact_invites_worker_cross_tenant ON public.artifact_invites FOR SELECT TO loop_runtime_worker USING (true);

-- Name: artifacts; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.artifacts ENABLE ROW LEVEL SECURITY;

-- Name: artifacts artifacts_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY artifacts_tenant_isolation ON public.artifacts USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: artifacts artifacts_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY artifacts_worker_cross_tenant ON public.artifacts FOR SELECT TO loop_runtime_worker USING (true);

-- Name: audit_log; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.audit_log ENABLE ROW LEVEL SECURITY;

-- Name: audit_log audit_log_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY audit_log_cloud_cross_tenant ON public.audit_log TO loop_console USING (true) WITH CHECK (true);

-- Name: audit_log audit_log_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY audit_log_tenant_isolation ON public.audit_log USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: audit_log audit_log_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY audit_log_worker_cross_tenant ON public.audit_log TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: builds; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.builds ENABLE ROW LEVEL SECURITY;

-- Name: builds builds_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY builds_cloud_cross_tenant ON public.builds TO loop_console USING (true) WITH CHECK (true);

-- Name: builds builds_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY builds_tenant_isolation ON public.builds USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: builds builds_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY builds_worker_cross_tenant ON public.builds TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: cost_counters; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.cost_counters ENABLE ROW LEVEL SECURITY;

-- Name: cost_counters cost_counters_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY cost_counters_cloud_cross_tenant ON public.cost_counters TO loop_console USING (true) WITH CHECK (true);

-- Name: cost_counters cost_counters_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY cost_counters_tenant_isolation ON public.cost_counters USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: cost_counters cost_counters_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY cost_counters_worker_cross_tenant ON public.cost_counters TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: custom_domains; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.custom_domains ENABLE ROW LEVEL SECURITY;

-- Name: custom_domains custom_domains_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY custom_domains_cloud_cross_tenant ON public.custom_domains TO loop_console USING (true) WITH CHECK (true);

-- Name: custom_domains custom_domains_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY custom_domains_tenant_isolation ON public.custom_domains USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: custom_domains custom_domains_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY custom_domains_worker_cross_tenant ON public.custom_domains TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: delivery_activation_effects; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.delivery_activation_effects ENABLE ROW LEVEL SECURITY;

-- Name: delivery_activation_effects delivery_activation_effects_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_activation_effects_tenant_isolation ON public.delivery_activation_effects USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: delivery_activation_effects delivery_activation_effects_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_activation_effects_worker_cross_tenant ON public.delivery_activation_effects TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: delivery_cell_states; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.delivery_cell_states ENABLE ROW LEVEL SECURITY;

-- Name: delivery_cell_states delivery_cell_states_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_cell_states_tenant_isolation ON public.delivery_cell_states USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: delivery_cell_states delivery_cell_states_worker_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_cell_states_worker_functions ON public.delivery_cell_states TO loop_runtime USING ((SESSION_USER = 'loop_runtime_worker'::name)) WITH CHECK ((SESSION_USER = 'loop_runtime_worker'::name));

-- Name: delivery_certification_requests; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.delivery_certification_requests ENABLE ROW LEVEL SECURITY;

-- Name: delivery_certification_requests delivery_certification_requests_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_certification_requests_tenant_isolation ON public.delivery_certification_requests USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: delivery_certification_requests delivery_certification_requests_worker_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_certification_requests_worker_functions ON public.delivery_certification_requests TO loop_runtime USING ((SESSION_USER = 'loop_runtime_worker'::name)) WITH CHECK ((SESSION_USER = 'loop_runtime_worker'::name));

-- Name: delivery_commands; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.delivery_commands ENABLE ROW LEVEL SECURITY;

-- Name: delivery_commands delivery_commands_restore; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_commands_restore ON public.delivery_commands TO loop_runtime USING (((SESSION_USER = CURRENT_USER) AND (current_setting('loop_runtime.delivery_restore'::text, true) = 'on'::text))) WITH CHECK (((SESSION_USER = CURRENT_USER) AND (current_setting('loop_runtime.delivery_restore'::text, true) = 'on'::text)));

-- Name: delivery_commands delivery_commands_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_commands_tenant_isolation ON public.delivery_commands USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: delivery_commands delivery_commands_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_commands_worker_cross_tenant ON public.delivery_commands FOR SELECT TO loop_runtime_worker USING (true);

-- Name: delivery_commands delivery_commands_worker_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_commands_worker_functions ON public.delivery_commands TO loop_runtime USING ((SESSION_USER = 'loop_runtime_worker'::name)) WITH CHECK ((SESSION_USER = 'loop_runtime_worker'::name));

-- Name: delivery_deletion_cells; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.delivery_deletion_cells ENABLE ROW LEVEL SECURITY;

-- Name: delivery_deletion_cells delivery_deletion_cells_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_deletion_cells_tenant_isolation ON public.delivery_deletion_cells USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: delivery_deletion_cells delivery_deletion_cells_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_deletion_cells_worker_cross_tenant ON public.delivery_deletion_cells FOR SELECT TO loop_runtime_worker USING (true);

-- Name: delivery_deletion_cells delivery_deletion_cells_worker_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_deletion_cells_worker_functions ON public.delivery_deletion_cells TO loop_runtime USING ((SESSION_USER = 'loop_runtime_worker'::name)) WITH CHECK ((SESSION_USER = 'loop_runtime_worker'::name));

-- Name: delivery_deletions; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.delivery_deletions ENABLE ROW LEVEL SECURITY;

-- Name: delivery_deletions delivery_deletions_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_deletions_tenant_isolation ON public.delivery_deletions USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: delivery_deletions delivery_deletions_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_deletions_worker_cross_tenant ON public.delivery_deletions FOR SELECT TO loop_runtime_worker USING (true);

-- Name: delivery_deletions delivery_deletions_worker_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_deletions_worker_functions ON public.delivery_deletions TO loop_runtime USING ((SESSION_USER = 'loop_runtime_worker'::name)) WITH CHECK ((SESSION_USER = 'loop_runtime_worker'::name));

-- Name: delivery_environments; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.delivery_environments ENABLE ROW LEVEL SECURITY;

-- Name: delivery_environments delivery_environments_restore; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_environments_restore ON public.delivery_environments TO loop_runtime USING (((SESSION_USER = CURRENT_USER) AND (current_setting('loop_runtime.delivery_restore'::text, true) = 'on'::text))) WITH CHECK (((SESSION_USER = CURRENT_USER) AND (current_setting('loop_runtime.delivery_restore'::text, true) = 'on'::text)));

-- Name: delivery_environments delivery_environments_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_environments_tenant_isolation ON public.delivery_environments USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: delivery_environments delivery_environments_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_environments_worker_cross_tenant ON public.delivery_environments FOR SELECT TO loop_runtime_worker USING (true);

-- Name: delivery_environments delivery_environments_worker_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_environments_worker_functions ON public.delivery_environments TO loop_runtime USING ((SESSION_USER = 'loop_runtime_worker'::name)) WITH CHECK ((SESSION_USER = 'loop_runtime_worker'::name));

-- Name: delivery_operations; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.delivery_operations ENABLE ROW LEVEL SECURITY;

-- Name: delivery_operations delivery_operations_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_operations_tenant_isolation ON public.delivery_operations USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: delivery_operations delivery_operations_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_operations_worker_cross_tenant ON public.delivery_operations FOR SELECT TO loop_runtime_worker USING (true);

-- Name: delivery_operations delivery_operations_worker_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_operations_worker_functions ON public.delivery_operations TO loop_runtime USING ((SESSION_USER = 'loop_runtime_worker'::name)) WITH CHECK ((SESSION_USER = 'loop_runtime_worker'::name));

-- Name: delivery_retired_uids; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.delivery_retired_uids ENABLE ROW LEVEL SECURITY;

-- Name: delivery_retired_uids delivery_retired_uids_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_retired_uids_tenant_isolation ON public.delivery_retired_uids USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: delivery_retired_uids delivery_retired_uids_worker_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_retired_uids_worker_functions ON public.delivery_retired_uids TO loop_runtime USING ((SESSION_USER = 'loop_runtime_worker'::name)) WITH CHECK ((SESSION_USER = 'loop_runtime_worker'::name));

-- Name: delivery_revisions; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.delivery_revisions ENABLE ROW LEVEL SECURITY;

-- Name: delivery_revisions delivery_revisions_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_revisions_tenant_isolation ON public.delivery_revisions USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: delivery_revisions delivery_revisions_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_revisions_worker_cross_tenant ON public.delivery_revisions FOR SELECT TO loop_runtime_worker USING (true);

-- Name: delivery_revisions delivery_revisions_worker_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY delivery_revisions_worker_functions ON public.delivery_revisions TO loop_runtime USING ((SESSION_USER = 'loop_runtime_worker'::name)) WITH CHECK ((SESSION_USER = 'loop_runtime_worker'::name));

-- Name: environment_demands; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.environment_demands ENABLE ROW LEVEL SECURITY;

-- Name: environment_demands environment_demands_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY environment_demands_tenant_isolation ON public.environment_demands USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: environment_demands environment_demands_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY environment_demands_worker_cross_tenant ON public.environment_demands TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: environment_targets; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.environment_targets ENABLE ROW LEVEL SECURITY;

-- Name: environment_targets environment_targets_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY environment_targets_cloud_cross_tenant ON public.environment_targets TO loop_console USING (true) WITH CHECK (true);

-- Name: environment_targets environment_targets_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY environment_targets_tenant_isolation ON public.environment_targets USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: environment_targets environment_targets_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY environment_targets_worker_cross_tenant ON public.environment_targets TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: github_installations; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.github_installations ENABLE ROW LEVEL SECURITY;

-- Name: github_installations github_installations_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY github_installations_cloud_cross_tenant ON public.github_installations TO loop_console USING (true) WITH CHECK (true);

-- Name: github_installations github_installations_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY github_installations_tenant_isolation ON public.github_installations USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: github_installations github_installations_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY github_installations_worker_cross_tenant ON public.github_installations TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: idempotency_keys; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.idempotency_keys ENABLE ROW LEVEL SECURITY;

-- Name: idempotency_keys idempotency_keys_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY idempotency_keys_cloud_cross_tenant ON public.idempotency_keys TO loop_console USING (true) WITH CHECK (true);

-- Name: idempotency_keys idempotency_keys_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY idempotency_keys_tenant_isolation ON public.idempotency_keys USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: idempotency_keys idempotency_keys_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY idempotency_keys_worker_cross_tenant ON public.idempotency_keys TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: lens_alert_rules; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.lens_alert_rules ENABLE ROW LEVEL SECURITY;

-- Name: lens_alert_rules lens_alert_rules_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY lens_alert_rules_cloud_cross_tenant ON public.lens_alert_rules TO loop_console USING (true) WITH CHECK (true);

-- Name: lens_alert_rules lens_alert_rules_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY lens_alert_rules_tenant_isolation ON public.lens_alert_rules USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: lens_alert_rules lens_alert_rules_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY lens_alert_rules_worker_cross_tenant ON public.lens_alert_rules TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: lens_saved_views; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.lens_saved_views ENABLE ROW LEVEL SECURITY;

-- Name: lens_saved_views lens_saved_views_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY lens_saved_views_cloud_cross_tenant ON public.lens_saved_views TO loop_console USING (true) WITH CHECK (true);

-- Name: lens_saved_views lens_saved_views_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY lens_saved_views_tenant_isolation ON public.lens_saved_views USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: lens_saved_views lens_saved_views_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY lens_saved_views_worker_cross_tenant ON public.lens_saved_views TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: loop_runtime_api_keys; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.loop_runtime_api_keys ENABLE ROW LEVEL SECURITY;

-- Name: loop_runtime_api_keys loop_runtime_api_keys_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY loop_runtime_api_keys_cloud_cross_tenant ON public.loop_runtime_api_keys TO loop_console USING (true) WITH CHECK (true);

-- Name: loop_runtime_api_keys loop_runtime_api_keys_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY loop_runtime_api_keys_tenant_isolation ON public.loop_runtime_api_keys USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: loop_runtime_api_keys loop_runtime_api_keys_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY loop_runtime_api_keys_worker_cross_tenant ON public.loop_runtime_api_keys TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: memory_exports; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.memory_exports ENABLE ROW LEVEL SECURITY;

-- Name: memory_exports memory_exports_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY memory_exports_cloud_cross_tenant ON public.memory_exports TO loop_console USING (true) WITH CHECK (true);

-- Name: memory_exports memory_exports_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY memory_exports_tenant_isolation ON public.memory_exports USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: memory_exports memory_exports_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY memory_exports_worker_cross_tenant ON public.memory_exports TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: memory_webhooks; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.memory_webhooks ENABLE ROW LEVEL SECURITY;

-- Name: memory_webhooks memory_webhooks_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY memory_webhooks_cloud_cross_tenant ON public.memory_webhooks TO loop_console USING (true) WITH CHECK (true);

-- Name: memory_webhooks memory_webhooks_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY memory_webhooks_tenant_isolation ON public.memory_webhooks USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: memory_webhooks memory_webhooks_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY memory_webhooks_worker_cross_tenant ON public.memory_webhooks TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: metering_cursor; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.metering_cursor ENABLE ROW LEVEL SECURITY;

-- Name: metering_cursor metering_cursor_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY metering_cursor_cloud_cross_tenant ON public.metering_cursor TO loop_console USING (true) WITH CHECK (true);

-- Name: metering_cursor metering_cursor_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY metering_cursor_tenant_isolation ON public.metering_cursor USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: metering_cursor metering_cursor_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY metering_cursor_worker_cross_tenant ON public.metering_cursor TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: platform_events; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.platform_events ENABLE ROW LEVEL SECURITY;

-- Name: platform_events platform_events_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY platform_events_cloud_cross_tenant ON public.platform_events TO loop_console USING (true) WITH CHECK (true);

-- Name: platform_events platform_events_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY platform_events_tenant_isolation ON public.platform_events USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: platform_events platform_events_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY platform_events_worker_cross_tenant ON public.platform_events TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: platform_events platform_events_workflow_run_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY platform_events_workflow_run_functions ON public.platform_events FOR INSERT TO loop_runtime WITH CHECK (((SESSION_USER = 'loop_runtime_worker'::name) AND (idempotency_key ~~ 'run/%'::text) AND (event_type ~~ 'run.%'::text)));

-- Name: preview_environments; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.preview_environments ENABLE ROW LEVEL SECURITY;

-- Name: preview_environments preview_environments_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY preview_environments_cloud_cross_tenant ON public.preview_environments TO loop_console USING (true) WITH CHECK (true);

-- Name: preview_environments preview_environments_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY preview_environments_tenant_isolation ON public.preview_environments USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: preview_environments preview_environments_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY preview_environments_worker_cross_tenant ON public.preview_environments TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: preview_slot; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.preview_slot ENABLE ROW LEVEL SECURITY;

-- Name: preview_slot preview_slot_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY preview_slot_cloud_cross_tenant ON public.preview_slot TO loop_console USING (true) WITH CHECK (true);

-- Name: preview_slot preview_slot_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY preview_slot_tenant_isolation ON public.preview_slot USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: preview_slot preview_slot_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY preview_slot_worker_cross_tenant ON public.preview_slot TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: project_deletions; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.project_deletions ENABLE ROW LEVEL SECURITY;

-- Name: project_deletions project_deletions_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY project_deletions_tenant_isolation ON public.project_deletions USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: project_deletions project_deletions_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY project_deletions_worker_cross_tenant ON public.project_deletions TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: project_repositories; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.project_repositories ENABLE ROW LEVEL SECURITY;

-- Name: project_repositories project_repositories_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY project_repositories_cloud_cross_tenant ON public.project_repositories TO loop_console USING (true) WITH CHECK (true);

-- Name: project_repositories project_repositories_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY project_repositories_tenant_isolation ON public.project_repositories USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: project_repositories project_repositories_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY project_repositories_worker_cross_tenant ON public.project_repositories TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: projects; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.projects ENABLE ROW LEVEL SECURITY;

-- Name: projects projects_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY projects_cloud_cross_tenant ON public.projects TO loop_console USING (true) WITH CHECK (true);

-- Name: projects projects_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY projects_tenant_isolation ON public.projects USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: projects projects_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY projects_worker_cross_tenant ON public.projects TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: registry_repository_deletions; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.registry_repository_deletions ENABLE ROW LEVEL SECURITY;

-- Name: registry_repository_deletions registry_repository_deletions_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY registry_repository_deletions_tenant_isolation ON public.registry_repository_deletions USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: registry_repository_deletions registry_repository_deletions_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY registry_repository_deletions_worker_cross_tenant ON public.registry_repository_deletions TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: release_app_attestations; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.release_app_attestations ENABLE ROW LEVEL SECURITY;

-- Name: release_app_attestations release_app_attestations_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY release_app_attestations_cloud_cross_tenant ON public.release_app_attestations TO loop_console USING (true) WITH CHECK (true);

-- Name: release_app_attestations release_app_attestations_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY release_app_attestations_tenant_isolation ON public.release_app_attestations USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: release_app_attestations release_app_attestations_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY release_app_attestations_worker_cross_tenant ON public.release_app_attestations TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: releases; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.releases ENABLE ROW LEVEL SECURITY;

-- Name: releases releases_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY releases_cloud_cross_tenant ON public.releases TO loop_console USING (true) WITH CHECK (true);

-- Name: releases releases_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY releases_tenant_isolation ON public.releases USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: releases releases_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY releases_worker_cross_tenant ON public.releases TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: rollbacks; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.rollbacks ENABLE ROW LEVEL SECURITY;

-- Name: rollbacks rollbacks_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY rollbacks_tenant_isolation ON public.rollbacks USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: rollbacks rollbacks_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY rollbacks_worker_cross_tenant ON public.rollbacks FOR SELECT TO loop_runtime_worker USING (true);

-- Name: rollbacks rollbacks_worker_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY rollbacks_worker_functions ON public.rollbacks TO loop_runtime USING ((SESSION_USER = 'loop_runtime_worker'::name)) WITH CHECK ((SESSION_USER = 'loop_runtime_worker'::name));

-- Name: scale_sync_queue; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.scale_sync_queue ENABLE ROW LEVEL SECURITY;

-- Name: scale_sync_queue scale_sync_queue_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY scale_sync_queue_tenant_isolation ON public.scale_sync_queue USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: scale_sync_queue scale_sync_queue_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY scale_sync_queue_worker_cross_tenant ON public.scale_sync_queue TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: secrets; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.secrets ENABLE ROW LEVEL SECURITY;

-- Name: secrets secrets_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY secrets_cloud_cross_tenant ON public.secrets TO loop_console USING (true) WITH CHECK (true);

-- Name: secrets secrets_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY secrets_tenant_isolation ON public.secrets USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: secrets secrets_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY secrets_worker_cross_tenant ON public.secrets TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: source_archive_deletions; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.source_archive_deletions ENABLE ROW LEVEL SECURITY;

-- Name: source_archive_deletions source_archive_deletions_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY source_archive_deletions_tenant_isolation ON public.source_archive_deletions USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: source_archive_deletions source_archive_deletions_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY source_archive_deletions_worker_cross_tenant ON public.source_archive_deletions TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: source_archives; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.source_archives ENABLE ROW LEVEL SECURITY;

-- Name: source_archives source_archives_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY source_archives_tenant_isolation ON public.source_archives USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: source_archives source_archives_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY source_archives_worker_cross_tenant ON public.source_archives TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: source_publications; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.source_publications ENABLE ROW LEVEL SECURITY;

-- Name: source_publications source_publications_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY source_publications_tenant_isolation ON public.source_publications USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: source_publications source_publications_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY source_publications_worker_cross_tenant ON public.source_publications TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: source_uploads; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.source_uploads ENABLE ROW LEVEL SECURITY;

-- Name: source_uploads source_uploads_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY source_uploads_tenant_isolation ON public.source_uploads USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: source_uploads source_uploads_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY source_uploads_worker_cross_tenant ON public.source_uploads TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: subscriptions; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.subscriptions ENABLE ROW LEVEL SECURITY;

-- Name: subscriptions subscriptions_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY subscriptions_cloud_cross_tenant ON public.subscriptions TO loop_console USING (true) WITH CHECK (true);

-- Name: subscriptions subscriptions_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY subscriptions_tenant_isolation ON public.subscriptions USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: subscriptions subscriptions_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY subscriptions_worker_cross_tenant ON public.subscriptions TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: team_invites; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.team_invites ENABLE ROW LEVEL SECURITY;

-- Name: team_invites team_invites_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY team_invites_cloud_cross_tenant ON public.team_invites TO loop_console USING (true) WITH CHECK (true);

-- Name: team_invites team_invites_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY team_invites_tenant_isolation ON public.team_invites USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: tenant_members; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.tenant_members ENABLE ROW LEVEL SECURITY;

-- Name: tenant_members tenant_members_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY tenant_members_cloud_cross_tenant ON public.tenant_members TO loop_console USING (true) WITH CHECK (true);

-- Name: tenant_members tenant_members_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY tenant_members_tenant_isolation ON public.tenant_members USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: tenant_members tenant_members_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY tenant_members_worker_cross_tenant ON public.tenant_members TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: tenant_tombstones; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.tenant_tombstones ENABLE ROW LEVEL SECURITY;

-- Name: tenant_tombstones tenant_tombstones_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY tenant_tombstones_cloud_cross_tenant ON public.tenant_tombstones TO loop_console USING (true) WITH CHECK (true);

-- Name: tenant_tombstones tenant_tombstones_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY tenant_tombstones_tenant_isolation ON public.tenant_tombstones USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: tenant_tombstones tenant_tombstones_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY tenant_tombstones_worker_cross_tenant ON public.tenant_tombstones TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: tenants; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.tenants ENABLE ROW LEVEL SECURITY;

-- Name: tenants tenants_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY tenants_cloud_cross_tenant ON public.tenants TO loop_console USING (true) WITH CHECK (true);

-- Name: tenants_pending_deletion; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.tenants_pending_deletion ENABLE ROW LEVEL SECURITY;

-- Name: tenants_pending_deletion tenants_pending_deletion_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY tenants_pending_deletion_cloud_cross_tenant ON public.tenants_pending_deletion TO loop_console USING (true) WITH CHECK (true);

-- Name: tenants_pending_deletion tenants_pending_deletion_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY tenants_pending_deletion_tenant_isolation ON public.tenants_pending_deletion USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: tenants_pending_deletion tenants_pending_deletion_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY tenants_pending_deletion_worker_cross_tenant ON public.tenants_pending_deletion TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: tenants tenants_self_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY tenants_self_isolation ON public.tenants USING ((id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((id = current_setting('app.tenant_id'::text, true)));

-- Name: tenants tenants_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY tenants_worker_cross_tenant ON public.tenants TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: usage_records; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.usage_records ENABLE ROW LEVEL SECURITY;

-- Name: usage_records usage_records_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY usage_records_cloud_cross_tenant ON public.usage_records TO loop_console USING (true) WITH CHECK (true);

-- Name: usage_records usage_records_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY usage_records_tenant_isolation ON public.usage_records USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: usage_records usage_records_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY usage_records_worker_cross_tenant ON public.usage_records TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: workflow_results_probes; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.workflow_results_probes ENABLE ROW LEVEL SECURITY;

-- Name: workflow_results_probes workflow_results_probes_worker_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflow_results_probes_worker_functions ON public.workflow_results_probes TO loop_runtime USING ((SESSION_USER = 'loop_runtime_worker'::name)) WITH CHECK ((SESSION_USER = 'loop_runtime_worker'::name));

-- Name: workflow_run_intents; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.workflow_run_intents ENABLE ROW LEVEL SECURITY;

-- Name: workflow_run_intents workflow_run_intents_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflow_run_intents_tenant_isolation ON public.workflow_run_intents USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: workflow_run_intents workflow_run_intents_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflow_run_intents_worker_cross_tenant ON public.workflow_run_intents FOR SELECT TO loop_runtime_worker USING (true);

-- Name: workflow_run_intents workflow_run_intents_worker_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflow_run_intents_worker_functions ON public.workflow_run_intents TO loop_runtime USING ((SESSION_USER = 'loop_runtime_worker'::name)) WITH CHECK ((SESSION_USER = 'loop_runtime_worker'::name));

-- Name: workflow_run_outputs; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.workflow_run_outputs ENABLE ROW LEVEL SECURITY;

-- Name: workflow_run_outputs workflow_run_outputs_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflow_run_outputs_tenant_isolation ON public.workflow_run_outputs USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: workflow_run_outputs workflow_run_outputs_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflow_run_outputs_worker_cross_tenant ON public.workflow_run_outputs FOR SELECT TO loop_runtime_worker USING (true);

-- Name: workflow_run_outputs workflow_run_outputs_worker_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflow_run_outputs_worker_functions ON public.workflow_run_outputs TO loop_runtime USING ((SESSION_USER = 'loop_runtime_worker'::name)) WITH CHECK ((SESSION_USER = 'loop_runtime_worker'::name));

-- Name: workflow_run_pods; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.workflow_run_pods ENABLE ROW LEVEL SECURITY;

-- Name: workflow_run_pods workflow_run_pods_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflow_run_pods_tenant_isolation ON public.workflow_run_pods USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: workflow_run_pods workflow_run_pods_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflow_run_pods_worker_cross_tenant ON public.workflow_run_pods FOR SELECT TO loop_runtime_worker USING (true);

-- Name: workflow_run_pods workflow_run_pods_worker_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflow_run_pods_worker_functions ON public.workflow_run_pods TO loop_runtime USING ((SESSION_USER = 'loop_runtime_worker'::name)) WITH CHECK ((SESSION_USER = 'loop_runtime_worker'::name));

-- Name: workflow_run_report_arrivals; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.workflow_run_report_arrivals ENABLE ROW LEVEL SECURITY;

-- Name: workflow_run_report_arrivals workflow_run_report_arrivals_worker_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflow_run_report_arrivals_worker_functions ON public.workflow_run_report_arrivals TO loop_runtime USING ((SESSION_USER = 'loop_runtime_worker'::name)) WITH CHECK ((SESSION_USER = 'loop_runtime_worker'::name));

-- Name: workflow_run_reports_used; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.workflow_run_reports_used ENABLE ROW LEVEL SECURITY;

-- Name: workflow_run_reports_used workflow_run_reports_used_worker_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflow_run_reports_used_worker_functions ON public.workflow_run_reports_used TO loop_runtime USING ((SESSION_USER = 'loop_runtime_worker'::name)) WITH CHECK ((SESSION_USER = 'loop_runtime_worker'::name));

-- Name: workflow_runs; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.workflow_runs ENABLE ROW LEVEL SECURITY;

-- Name: workflow_runs workflow_runs_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflow_runs_tenant_isolation ON public.workflow_runs USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: workflow_runs workflow_runs_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflow_runs_worker_cross_tenant ON public.workflow_runs FOR SELECT TO loop_runtime_worker USING (true);

-- Name: workflow_runs workflow_runs_worker_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflow_runs_worker_functions ON public.workflow_runs TO loop_runtime USING ((SESSION_USER = 'loop_runtime_worker'::name)) WITH CHECK ((SESSION_USER = 'loop_runtime_worker'::name));

-- Name: workflow_stages; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.workflow_stages ENABLE ROW LEVEL SECURITY;

-- Name: workflow_stages workflow_stages_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflow_stages_tenant_isolation ON public.workflow_stages USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: workflow_stages workflow_stages_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflow_stages_worker_cross_tenant ON public.workflow_stages FOR SELECT TO loop_runtime_worker USING (true);

-- Name: workflow_stages workflow_stages_worker_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflow_stages_worker_functions ON public.workflow_stages TO loop_runtime USING ((SESSION_USER = 'loop_runtime_worker'::name)) WITH CHECK ((SESSION_USER = 'loop_runtime_worker'::name));

-- Name: workflows; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.workflows ENABLE ROW LEVEL SECURITY;

-- Name: workflows workflows_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflows_tenant_isolation ON public.workflows USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: workflows workflows_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflows_worker_cross_tenant ON public.workflows FOR SELECT TO loop_runtime_worker USING (true);

-- Name: workflows workflows_worker_functions; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workflows_worker_functions ON public.workflows TO loop_runtime USING ((SESSION_USER = 'loop_runtime_worker'::name)) WITH CHECK ((SESSION_USER = 'loop_runtime_worker'::name));

-- Name: workspace_webhook_deliveries; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.workspace_webhook_deliveries ENABLE ROW LEVEL SECURITY;

-- Name: workspace_webhook_deliveries workspace_webhook_deliveries_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workspace_webhook_deliveries_cloud_cross_tenant ON public.workspace_webhook_deliveries TO loop_console USING (true) WITH CHECK (true);

-- Name: workspace_webhook_deliveries workspace_webhook_deliveries_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workspace_webhook_deliveries_tenant_isolation ON public.workspace_webhook_deliveries USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: workspace_webhook_deliveries workspace_webhook_deliveries_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workspace_webhook_deliveries_worker_cross_tenant ON public.workspace_webhook_deliveries TO loop_runtime_worker USING (true) WITH CHECK (true);

-- Name: workspace_webhooks; Type: ROW SECURITY; Schema: public; Owner: -

ALTER TABLE public.workspace_webhooks ENABLE ROW LEVEL SECURITY;

-- Name: workspace_webhooks workspace_webhooks_cloud_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workspace_webhooks_cloud_cross_tenant ON public.workspace_webhooks TO loop_console USING (true) WITH CHECK (true);

-- Name: workspace_webhooks workspace_webhooks_tenant_isolation; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workspace_webhooks_tenant_isolation ON public.workspace_webhooks USING ((tenant_id = current_setting('app.tenant_id'::text, true))) WITH CHECK ((tenant_id = current_setting('app.tenant_id'::text, true)));

-- Name: workspace_webhooks workspace_webhooks_worker_cross_tenant; Type: POLICY; Schema: public; Owner: -

CREATE POLICY workspace_webhooks_worker_cross_tenant ON public.workspace_webhooks TO loop_runtime_worker USING (true) WITH CHECK (true);

-- PostgreSQL database dump complete
