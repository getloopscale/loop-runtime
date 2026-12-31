-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The removal of an environment's last app through the delivery outbox (#1999; plan, the app
-- removal row and section R4; formal/delivery/ActivationDecision.tla EmptyIntents).
--
-- delivery_request_operation takes remove_app with the ACTIVE release and the empty snapshot
-- the API rendered from it at request time. It refuses the removal while any operation of
-- the environment is in flight or pending (LD003, naming it), and when the release is no
-- longer the environment's ACTIVE one or the configuration changed since the render (LD044).
-- A removal therefore never waits behind another operation, and never starts from anything
-- but the revision it was rendered from.
--
-- delivery_decide activates a revision with no component only for remove_app; any other
-- kind is still refused with "the revision has no component". The terminal of a removal that
-- succeeded (remove_app.succeeded), its release going from ACTIVE to SUPERSEDED and the
-- environment target losing its ACTIVE release are one transaction (PointerFollowsTheTerminal).
-- The environment then serves no release, so a change of configuration has none to render.
BEGIN;

DO $$
DECLARE
    deadline TIMESTAMPTZ := clock_timestamp() + interval '5 minutes';
BEGIN
    LOOP
        BEGIN
            LOCK TABLE delivery_environments, delivery_operations, delivery_revisions IN ACCESS EXCLUSIVE MODE NOWAIT;
            EXIT;
        EXCEPTION WHEN lock_not_available THEN
            IF clock_timestamp() > deadline THEN
                RAISE EXCEPTION 'delivery_remove_app could not take the delivery tables alone in 5 minutes'
                    USING ERRCODE = 'lock_not_available';
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
END
$$;

ALTER TABLE delivery_operations
    DROP CONSTRAINT delivery_operations_operation_kind_check,
    ADD CONSTRAINT delivery_operations_operation_kind_check
        CHECK (operation_kind IN ('deploy', 'rollback', 'promote', 'scale', 'pause', 'resume', 'domain', 'remove_app'));

-- The end of a removal that succeeded, in the transaction of its terminal, under the tenant's
-- scope its caller set: the release it removed the last app of goes from ACTIVE to SUPERSEDED,
-- and the environment target has no ACTIVE release any more. The target stays: the
-- environment is alive and Empty, and a later deploy points it at a release again. The
-- releases are locked as delivery_end_release locks them, the ACTIVE one in id order, so a
-- project deletion's cascade and this end cannot deadlock. A release no longer ACTIVE (the
-- cascade cancelled it) keeps its state. Not executable by any role.
CREATE FUNCTION delivery_end_removal(p_tenant_id TEXT, p_environment_uid UUID, p_release_id TEXT)
RETURNS VOID
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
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

-- replaces function delivery_record_operation_end from delivery_rollback_promote_release
CREATE OR REPLACE FUNCTION delivery_record_operation_end(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_transition TEXT, p_reason_code TEXT, p_reason TEXT, p_superseded_by UUID, p_failed_kind TEXT)
RETURNS BIGINT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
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

-- replaces function delivery_served_release from delivery_configuration_operations
CREATE OR REPLACE FUNCTION delivery_served_release(p_environment_uid UUID)
RETURNS TEXT
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT CASE WHEN o.operation_kind = 'remove_app' THEN NULL ELSE o.release_id END
    FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.state = 'succeeded' AND o.release_id IS NOT NULL
    ORDER BY o.revision DESC LIMIT 1
$$;

-- replaces function delivery_decide from delivery_decision
CREATE OR REPLACE FUNCTION delivery_decide(p_environment_uid UUID, p_request_id UUID)
RETURNS TABLE (outcome TEXT, operation_id UUID, revision BIGINT, reason TEXT)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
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
    -- A component of the revision reported for its intent and not Ready is a negative
    -- observation: it holds the activation back whatever else is missing.
    SELECT format('component %s is %s: %s', c->>'name', c->>'state', c->>'reason') INTO bad
    FROM jsonb_array_elements(st.status_components) e(c)
    WHERE c->>'name' = ANY (required) AND c->>'state' <> 'Ready'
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

-- replaces function delivery_request_operation from delivery_configuration_operations
CREATE OR REPLACE FUNCTION delivery_request_operation(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_operation_kind TEXT, p_request_digest TEXT, p_snapshot BYTEA, p_release_id TEXT,
    p_source_environment_uid UUID, p_correlation_id TEXT, p_configuration JSONB, p_configuration_version BIGINT)
RETURNS TABLE (outcome TEXT, state TEXT, revision BIGINT, superseded_operation_ids UUID[])
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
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

REVOKE ALL ON FUNCTION delivery_end_removal(TEXT, UUID, TEXT) FROM PUBLIC;

COMMIT;
