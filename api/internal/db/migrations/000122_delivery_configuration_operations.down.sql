-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Takes delivery_configuration_operations back. It refuses (55000) while any change of configuration is recorded, any
-- operation is starting, or a pending deploy holds no snapshot: the schema before it has no
-- place for them.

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
                RAISE EXCEPTION 'the rollback of delivery_configuration_operations could not take the delivery tables alone in 5 minutes'
                    USING ERRCODE = 'lock_not_available';
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
END
$$;

ALTER TABLE delivery_operations NO FORCE ROW LEVEL SECURITY;
DO $$
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION 'the rollback of delivery_configuration_operations runs under READ COMMITTED, not %', current_setting('transaction_isolation')
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (SELECT 1 FROM delivery_operations
               WHERE configuration_seq IS NOT NULL OR state = 'starting'
                  OR (state = 'pending' AND pending_snapshot IS NULL)
                  OR (state IN ('succeeded', 'failed') AND revision IS NULL)) THEN
        RAISE EXCEPTION 'changes of configuration, starting operations, pending ones without a snapshot or ended ones without a revision are recorded: delivery_configuration_operations cannot be taken back without losing them'
            USING ERRCODE = '55000';
    END IF;
END
$$;
ALTER TABLE delivery_operations FORCE ROW LEVEL SECURITY;

-- The body of 000116.
CREATE OR REPLACE FUNCTION delivery_reason_code_fits(p_transition TEXT, p_reason_code TEXT)
RETURNS BOOLEAN
LANGUAGE sql IMMUTABLE STRICT
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT CASE p_transition
        WHEN 'pending' THEN p_reason_code = ''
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
        WHEN 'cancelled' THEN p_reason_code = 'CANCELLED_BY_USER'
        WHEN 'superseded' THEN p_reason_code = 'SUPERSEDED'
        ELSE false
    END
$$;

-- The bodies of 000106, 000113 and 000114.
CREATE OR REPLACE FUNCTION delivery_operations_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.state NOT IN ('pending', 'in_flight') THEN
        RAISE EXCEPTION 'delivery operation % ended as % and never changes again', OLD.operation_id, OLD.state
            USING ERRCODE = 'check_violation';
    END IF;
    IF (NEW.environment_uid, NEW.operation_id, NEW.tenant_id, NEW.operation_kind, NEW.release_id,
        NEW.source_environment_uid, NEW.correlation_id, NEW.created_at, NEW.request_digest)
       IS DISTINCT FROM
       (OLD.environment_uid, OLD.operation_id, OLD.tenant_id, OLD.operation_kind, OLD.release_id,
        OLD.source_environment_uid, OLD.correlation_id, OLD.created_at, OLD.request_digest)
       OR (NEW.revision IS DISTINCT FROM OLD.revision
           AND NOT (OLD.state = 'pending' AND OLD.revision IS NULL AND NEW.state = 'in_flight'))
       OR (OLD.state = 'in_flight' AND NEW.state = 'pending')
       OR (NEW.state = 'pending' AND NEW.pending_snapshot IS DISTINCT FROM OLD.pending_snapshot) THEN
        RAISE EXCEPTION 'delivery operation % keeps its identity', OLD.operation_id
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;

CREATE OR REPLACE FUNCTION delivery_revisions_operation_guard() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    ended TEXT;
BEGIN
    SELECT o.state INTO ended FROM public.delivery_operations o
    WHERE o.environment_uid = NEW.environment_uid AND o.operation_id = NEW.operation_id AND o.state <> 'pending';
    IF FOUND THEN
        RAISE EXCEPTION 'operation % of environment % was recorded as an operation that is %, not a revision',
            NEW.operation_id, NEW.environment_uid, ended USING ERRCODE = 'LD002';
    END IF;
    RETURN NEW;
END
$$;

CREATE OR REPLACE FUNCTION delivery_terminal_event_type(p_operation_kind TEXT, p_transition TEXT)
RETURNS TEXT
LANGUAGE sql IMMUTABLE STRICT
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT CASE
        WHEN p_transition = 'cancelled' THEN 'deploy.cancelled'
        WHEN p_operation_kind = 'rollback' THEN 'rollback.' || p_transition
        ELSE 'deploy.' || p_transition
    END
$$;

CREATE OR REPLACE FUNCTION delivery_operations_name_a_release() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    prev TEXT;
BEGIN
    prev := current_setting('app.tenant_id', true);
    PERFORM set_config('app.tenant_id', NEW.tenant_id, true);
    PERFORM public.delivery_release_of(NEW.tenant_id, NEW.environment_uid, NEW.operation_id, NEW.release_id);
    PERFORM set_config('app.tenant_id', COALESCE(prev, ''), true);
    RETURN NULL;
END
$$;

CREATE OR REPLACE FUNCTION delivery_record_operation_end(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_transition TEXT, p_reason_code TEXT, p_reason TEXT, p_superseded_by UUID)
RETURNS BIGINT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    env  public.delivery_environments;
    op   public.delivery_operations;
    src  public.delivery_environments;
    k    TEXT;
    ev   BIGINT;
    prev TEXT;
BEGIN
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid;
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id;
    k := 'delivery/' || op.environment_uid::text || '/' || op.operation_id::text || '/' || p_transition;

    IF op.source_environment_uid IS NOT NULL THEN
        SELECT * INTO src FROM public.delivery_environments s WHERE s.environment_uid = op.source_environment_uid;
    END IF;
    -- platform_events is scoped by app.tenant_id for the schema's owner; the tenant's scope is
    -- set for the insert alone and the caller's is put back.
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
            'revision', op.revision,
            'release_id', op.release_id,
            'source_environment', src.environment,
            'superseded_by', p_superseded_by,
            'status', CASE p_transition WHEN 'succeeded' THEN 'success' ELSE p_transition END,
            'reason_code', NULLIF(p_reason_code, ''),
            'reason', NULLIF(p_reason, ''),
            'occurred_at', to_char(clock_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'))),
        'loop-runtime-api')
    RETURNING id INTO ev;
    -- releases is scoped the same way: the release moves under the tenant's scope too.
    IF op.operation_kind = 'deploy' THEN
        PERFORM public.delivery_end_release(p_tenant_id, p_environment_uid, p_operation_id, op.release_id,
            p_transition);
    END IF;
    PERFORM set_config('app.tenant_id', COALESCE(prev, ''), true);
    UPDATE public.delivery_operations o
    SET state = p_transition, reason_code = p_reason_code, reason = p_reason,
        terminal_event_key = k, terminal_event_id = ev, finished_at = clock_timestamp(),
        pending_snapshot = NULL, superseded_by = p_superseded_by
    WHERE o.environment_uid = op.environment_uid AND o.operation_id = op.operation_id;
    RETURN ev;
END
$$;

CREATE OR REPLACE FUNCTION delivery_start_pending_operation(p_environment_uid UUID)
RETURNS UUID
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    op  public.delivery_operations;
    rev public.delivery_revisions;
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION 'a terminal transition runs under READ COMMITTED, not %: an older snapshot misses the operation that waits',
            current_setting('transaction_isolation') USING ERRCODE = 'LD035';
    END IF;
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
    FOR UPDATE;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;
    rev := public.delivery_append_revision(p_environment_uid, op.operation_id, op.operation_kind,
        op.request_digest, op.pending_snapshot);
    UPDATE public.delivery_environments e SET pending_operation_id = NULL
    WHERE e.environment_uid = p_environment_uid;
    UPDATE public.delivery_operations o
    SET state = 'in_flight', revision = rev.revision, pending_snapshot = NULL
    WHERE o.environment_uid = op.environment_uid AND o.operation_id = op.operation_id;
    RETURN op.operation_id;
END
$$;

CREATE OR REPLACE FUNCTION delivery_finish_operation(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_expected_revision BIGINT, p_transition TEXT, p_reason_code TEXT, p_reason TEXT)
RETURNS TABLE (outcome TEXT, event_id BIGINT)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    env  public.delivery_environments;
    op   public.delivery_operations;
    rev  public.delivery_revisions;
    ev   BIGINT;
BEGIN
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id, p_expected_revision, p_transition, p_reason_code,
                 p_reason) > 0 THEN
        RAISE EXCEPTION 'delivery_finish_operation takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_transition NOT IN ('succeeded', 'failed', 'cancelled')
       OR NOT public.delivery_reason_code_fits(p_transition, p_reason_code)
       OR (p_transition = 'succeeded' AND p_reason <> '')
       OR octet_length(p_reason) > 1024 THEN
        RAISE EXCEPTION 'delivery_finish_operation: transition % does not take reason code %, a success takes no reason, and a reason is at most 1024 bytes',
            p_transition, p_reason_code USING ERRCODE = 'LD006';
    END IF;

    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not in tenant %', p_environment_uid, p_tenant_id
            USING ERRCODE = 'LD001';
    END IF;
    -- A restored database decides nothing until recovery ends (000104): an end moves the
    -- pointer or writes a terminal event, so it waits as a settlement does.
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
    -- The caller decided about one revision: an operation of another, or of none yet, is a
    -- bug of the caller, refused before anything is read as decided.
    IF op.revision IS DISTINCT FROM p_expected_revision THEN
        RAISE EXCEPTION 'operation % of environment % recorded revision %, not %', p_operation_id,
            p_environment_uid, op.revision, p_expected_revision USING ERRCODE = 'LD031';
    END IF;
    IF op.state <> 'in_flight' THEN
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
    SELECT * INTO rev FROM public.delivery_revisions r
    WHERE r.environment_uid = op.environment_uid AND r.revision = op.revision;

    IF p_transition = 'succeeded' THEN
        IF NOT EXISTS (SELECT 1 FROM public.delivery_cell_states c
                       WHERE c.environment_uid = rev.environment_uid AND c.cell_id = rev.cell_id
                         AND c.acked_epoch = rev.placement_epoch AND c.acked_revision = rev.revision) THEN
            RAISE EXCEPTION 'revision % of environment % is not acknowledged by cell %', rev.revision,
                p_environment_uid, rev.cell_id USING ERRCODE = 'LD032';
        END IF;
        UPDATE public.delivery_environments e SET active_revision = op.revision
        WHERE e.environment_uid = env.environment_uid;
    END IF;

    ev := public.delivery_record_operation_end(p_tenant_id, p_environment_uid, p_operation_id,
        p_transition, p_reason_code, p_reason, NULL);
    -- The environment admits its next operation: the one that waited starts now, in this
    -- operation's place; with none waiting the environment goes free.
    IF public.delivery_start_pending_operation(env.environment_uid) IS NULL THEN
        UPDATE public.delivery_environments e SET inflight_operation_id = NULL, inflight_operation_kind = NULL
        WHERE e.environment_uid = env.environment_uid;
    END IF;
    RETURN QUERY SELECT 'finished'::text, ev;
END
$$;

CREATE OR REPLACE FUNCTION delivery_cancel(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID)
RETURNS TABLE (outcome TEXT, operation_id UUID, revision BIGINT, reason TEXT)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;
    op  public.delivery_operations;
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
    IF op.state = 'pending' THEN
        UPDATE public.delivery_environments e SET pending_operation_id = NULL
        WHERE e.environment_uid = p_environment_uid;
        PERFORM public.delivery_record_operation_end(p_tenant_id, p_environment_uid, p_operation_id,
            'cancelled', 'CANCELLED_BY_USER', '', NULL);
        RETURN QUERY SELECT 'cancelled'::text, op.operation_id, NULL::bigint, ''::text;
        RETURN;
    END IF;
    IF env.inflight_operation_id IS DISTINCT FROM p_operation_id THEN
        RETURN QUERY SELECT 'stale'::text, op.operation_id, op.revision, format('the operation ended as %s', op.state);
        RETURN;
    END IF;
    -- The operation that waits, before the commands: the finish below starts it.
    PERFORM 1 FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
    FOR UPDATE;
    -- The revision's command not acknowledged yet is not delivered any more: superseded,
    -- its claim dropped, so a claim taken before cannot acknowledge it. A command already
    -- acknowledged was written to the cell; its compensation (section 4.7) is not recorded
    -- yet.
    UPDATE public.delivery_commands c
    SET state = 'superseded', completed_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE c.environment_uid = p_environment_uid AND c.revision = op.revision AND c.state = 'pending';
    PERFORM public.delivery_finish_operation(p_tenant_id, p_environment_uid, p_operation_id, op.revision,
        'cancelled', 'CANCELLED_BY_USER', '');
    RETURN QUERY SELECT 'cancelled'::text, op.operation_id, op.revision, ''::text;
END
$$;

CREATE OR REPLACE FUNCTION delivery_begin_operation(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_operation_kind TEXT, p_request_digest TEXT, p_snapshot BYTEA, p_release_id TEXT,
    p_source_environment_uid UUID, p_correlation_id TEXT)
RETURNS TABLE (replayed BOOLEAN, environment_uid UUID, revision BIGINT, placement_epoch BIGINT,
    cell_id TEXT, operation_id UUID, operation_kind TEXT, request_digest TEXT, snapshot_digest TEXT)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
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
        IF p_source_environment_uid IS NOT NULL AND NOT EXISTS (
            SELECT 1 FROM public.delivery_environments s
            WHERE s.environment_uid = p_source_environment_uid AND s.tenant_id = p_tenant_id) THEN
            RAISE EXCEPTION 'source environment % is not in tenant %', p_source_environment_uid, p_tenant_id
                USING ERRCODE = 'LD001';
        END IF;
        INSERT INTO public.delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
            revision, release_id, source_environment_uid, correlation_id)
        VALUES (p_environment_uid, p_operation_id, p_tenant_id, p_operation_kind, rev.revision, p_release_id,
            p_source_environment_uid, NULLIF(p_correlation_id, ''));
    END IF;
    RETURN QUERY SELECT rev.replayed, rev.environment_uid, rev.revision, rev.placement_epoch, rev.cell_id,
        rev.operation_id, rev.operation_kind, rev.request_digest, rev.snapshot_digest;
END
$$;


DROP FUNCTION delivery_request_operation(TEXT, UUID, UUID, TEXT, TEXT, BYTEA, TEXT, UUID, TEXT, JSONB, BIGINT);
CREATE FUNCTION delivery_request_operation(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_operation_kind TEXT, p_request_digest TEXT, p_snapshot BYTEA, p_release_id TEXT,
    p_source_environment_uid UUID, p_correlation_id TEXT)
RETURNS TABLE (outcome TEXT, state TEXT, revision BIGINT, superseded_operation_id UUID)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    env      public.delivery_environments;
    op       public.delivery_operations;
    asked    TEXT;
    rev      public.delivery_revisions;
    waiting  UUID;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_request_operation');
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id, p_operation_kind, p_request_digest,
                 p_snapshot, p_release_id) > 0 THEN
        RAISE EXCEPTION 'delivery_request_operation takes no NULL argument but the source and the correlation'
            USING ERRCODE = 'LD006';
    END IF;
    IF p_operation_kind NOT IN ('deploy', 'rollback', 'promote') THEN
        RAISE EXCEPTION 'delivery_request_operation does not start operation kind %', p_operation_kind
            USING ERRCODE = 'LD005';
    END IF;
    IF p_operation_id = '00000000-0000-0000-0000-000000000000'::uuid
       OR p_release_id = '' OR octet_length(p_release_id) > 128
       OR (p_operation_kind = 'promote') <> (p_source_environment_uid IS NOT NULL)
       OR p_source_environment_uid = p_environment_uid
       OR octet_length(p_correlation_id) > 128 THEN
        RAISE EXCEPTION 'delivery_request_operation: the zero operation ID, an empty or long release ID, a source for a kind other than promote or none for a promote, or a long correlation ID'
            USING ERRCODE = 'LD006';
    END IF;

    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = p_environment_uid AND e.deleted_at IS NULL
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not live in tenant %', p_environment_uid, p_tenant_id
            USING ERRCODE = 'LD001';
    END IF;
    -- A restored database decides nothing until recovery compared it with the cell (000104).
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
                        AND op.release_id = p_release_id
                        AND op.source_environment_uid IS NOT DISTINCT FROM p_source_environment_uid, false) THEN
            RAISE EXCEPTION 'operation % of environment % was asked for with another request', p_operation_id, p_environment_uid
                USING ERRCODE = 'LD002';
        END IF;
        -- The one this request superseded when it was recorded, if any, as the first answer said.
        RETURN QUERY SELECT 'replayed'::text, op.state, op.revision,
            (SELECT s.operation_id FROM public.delivery_operations s
             WHERE s.environment_uid = op.environment_uid AND s.superseded_by = op.operation_id);
        RETURN;
    END IF;
    -- A revision recorded under the same ID without an operation is another request.
    IF EXISTS (SELECT 1 FROM public.delivery_revisions r
               WHERE r.environment_uid = p_environment_uid AND r.operation_id = p_operation_id) THEN
        RAISE EXCEPTION 'operation % of environment % recorded a revision with another request', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD002';
    END IF;
    -- The bound delivery_revisions holds every snapshot to (000107), with the same error, for
    -- the operation that starts now and the one that waits.
    IF cardinality(public.delivery_required_components(p_snapshot)) > 64 THEN
        RAISE EXCEPTION 'the snapshot of operation % holds more than 64 components', p_operation_id
            USING ERRCODE = 'check_violation';
    END IF;
    IF p_source_environment_uid IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM public.delivery_environments s
        WHERE s.environment_uid = p_source_environment_uid AND s.tenant_id = p_tenant_id) THEN
        RAISE EXCEPTION 'source environment % is not in tenant %', p_source_environment_uid, p_tenant_id
            USING ERRCODE = 'LD001';
    END IF;

    IF env.inflight_operation_id IS NULL THEN
        rev := public.delivery_append_revision(env.environment_uid, p_operation_id, p_operation_kind,
            p_request_digest, p_snapshot);
        INSERT INTO public.delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
            revision, release_id, source_environment_uid, correlation_id, request_digest)
        VALUES (p_environment_uid, p_operation_id, p_tenant_id, p_operation_kind, rev.revision, p_release_id,
            p_source_environment_uid, NULLIF(p_correlation_id, ''), p_request_digest);
        RETURN QUERY SELECT 'started'::text, 'in_flight'::text, rev.revision, NULL::uuid;
        RETURN;
    END IF;

    -- The newest request wins: the one that waited ends, and this one waits in its place.
    SELECT o.operation_id INTO waiting FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.state = 'pending'
    FOR UPDATE;
    IF waiting IS NOT NULL THEN
        PERFORM public.delivery_record_operation_end(p_tenant_id, p_environment_uid, waiting,
            'superseded', 'SUPERSEDED', '', p_operation_id);
    END IF;
    INSERT INTO public.delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
        revision, release_id, source_environment_uid, correlation_id, state, request_digest, pending_snapshot)
    VALUES (p_environment_uid, p_operation_id, p_tenant_id, p_operation_kind, NULL, p_release_id,
        p_source_environment_uid, NULLIF(p_correlation_id, ''), 'pending', p_request_digest, p_snapshot);
    UPDATE public.delivery_environments e SET pending_operation_id = p_operation_id
    WHERE e.environment_uid = p_environment_uid;
    RETURN QUERY SELECT 'pending'::text, 'pending'::text, NULL::bigint, waiting;
END
$$;

REVOKE ALL ON FUNCTION delivery_request_operation(TEXT, UUID, UUID, TEXT, TEXT, BYTEA, TEXT, UUID, TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delivery_request_operation(TEXT, UUID, UUID, TEXT, TEXT, BYTEA, TEXT, UUID, TEXT) TO loop_runtime_worker;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'GRANT EXECUTE ON FUNCTION delivery_request_operation(TEXT, UUID, UUID, TEXT, TEXT, BYTEA, TEXT, UUID, TEXT) TO loop_runtime_api';
    END IF;
END
$$;

DROP FUNCTION delivery_render_input(UUID), delivery_render_operation(UUID, UUID, JSONB, BYTEA),
    delivery_fail_render(UUID, UUID, JSONB, TEXT), delivery_configuration_version(TEXT, UUID),
    delivery_finish_operation(TEXT, UUID, UUID, BIGINT, TEXT, TEXT, TEXT, TEXT),
    delivery_start_operation(UUID, UUID),
    delivery_supersede_kind_in_set(TEXT, UUID, UUID, TEXT, UUID),
    delivery_record_operation_end(TEXT, UUID, UUID, TEXT, TEXT, TEXT, UUID, TEXT),
    delivery_served_release(UUID), delivery_render_changes(UUID, UUID), delivery_set_changes(UUID, UUID),
    delivery_desired_changes(UUID);

DROP TRIGGER delivery_operations_name_a_release ON delivery_operations;
CREATE CONSTRAINT TRIGGER delivery_operations_name_a_release
    AFTER INSERT ON delivery_operations DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (NEW.operation_kind = 'deploy')
    EXECUTE FUNCTION delivery_operations_name_a_release();

DROP INDEX delivery_operations_configuration_order;
DROP INDEX delivery_operations_members;
DROP INDEX delivery_operations_one_pending;
CREATE UNIQUE INDEX delivery_operations_one_pending ON delivery_operations (environment_uid)
    WHERE state = 'pending';

ALTER TABLE delivery_operations
    DROP CONSTRAINT delivery_operations_pending,
    DROP CONSTRAINT delivery_operations_member,
    DROP CONSTRAINT delivery_operations_folded_into,
    DROP CONSTRAINT delivery_operations_release_of_kind,
    DROP CONSTRAINT delivery_operations_operation_kind_check,
    DROP CONSTRAINT delivery_operations_state_check,
    DROP CONSTRAINT delivery_operations_finished,
    DROP COLUMN configuration,
    DROP COLUMN configuration_seq,
    DROP COLUMN snapshot_configuration_version,
    DROP COLUMN rendered_configuration,
    DROP COLUMN folded_into_operation_id,
    DROP COLUMN starting_at,
    ALTER COLUMN release_id SET NOT NULL,
    ADD CONSTRAINT delivery_operations_release_id_check CHECK (release_id <> '' AND octet_length(release_id) <= 128),
    ADD CONSTRAINT delivery_operations_operation_kind_check CHECK (operation_kind IN ('deploy', 'rollback', 'promote')),
    ADD CONSTRAINT delivery_operations_state_check
        CHECK (state IN ('pending', 'in_flight', 'succeeded', 'failed', 'cancelled', 'superseded')),
    ADD CONSTRAINT delivery_operations_finished
        CHECK ((state IN ('pending', 'in_flight')) = (finished_at IS NULL)
               AND (state IN ('pending', 'in_flight')) = (terminal_event_key IS NULL)
               AND (state IN ('pending', 'in_flight')) = (terminal_event_id IS NULL)),
    ADD CONSTRAINT delivery_operations_pending
        CHECK ((state = 'pending') = (pending_snapshot IS NOT NULL)
               AND (state <> 'pending' OR request_digest IS NOT NULL)
               AND (state NOT IN ('pending', 'superseded') OR revision IS NULL)
               AND (state NOT IN ('in_flight', 'succeeded', 'failed') OR revision IS NOT NULL)
               AND (state = 'superseded') = (superseded_by IS NOT NULL));

DROP FUNCTION delivery_is_configuration_kind(TEXT);
ALTER TABLE delivery_environments DROP COLUMN configuration_version;

COMMIT;
