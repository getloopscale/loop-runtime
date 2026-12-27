-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Takes 000113 back. It refuses (55000) while any operation is pending, was superseded or
-- was cancelled while pending: the schema before it has no place for an operation without
-- a revision.

BEGIN;

-- The tables this migration changes, all at once and never waiting while it holds one of
-- them, as 000107 takes its tables: a transaction that read delivery_operations and then
-- calls a function that locks delivery_environments would otherwise close a cycle with it.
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
                RAISE EXCEPTION 'the rollback of 000113 could not take the delivery tables alone in 5 minutes'
                    USING ERRCODE = 'lock_not_available';
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
END
$$;

-- The forced row security is set aside for the check, as only the owner can: without a
-- tenant scope the owner would see no row.
ALTER TABLE delivery_operations NO FORCE ROW LEVEL SECURITY;
DO $$
BEGIN
    -- Under READ COMMITTED only, as 000106's rollback: a snapshot taken before the locks
    -- would miss an operation committed while they were awaited.
    IF current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION 'the rollback of 000113 runs under READ COMMITTED, not %', current_setting('transaction_isolation')
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (SELECT 1 FROM delivery_operations WHERE revision IS NULL) THEN
        RAISE EXCEPTION 'delivery operations without a revision are recorded: 000113 cannot be taken back without losing them'
            USING ERRCODE = '55000';
    END IF;
END
$$;
ALTER TABLE delivery_operations FORCE ROW LEVEL SECURITY;

-- 000106's reason codes, which know no pending state.
CREATE OR REPLACE FUNCTION delivery_reason_code_fits(p_transition TEXT, p_reason_code TEXT)
RETURNS BOOLEAN
LANGUAGE sql IMMUTABLE STRICT
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT CASE p_transition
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
            'PLATFORM_ERROR')
        WHEN 'cancelled' THEN p_reason_code = 'CANCELLED_BY_USER'
        WHEN 'superseded' THEN p_reason_code = 'SUPERSEDED'
        ELSE false
    END
$$;

-- 000106's guard, under which an operation starts in flight.
CREATE OR REPLACE FUNCTION delivery_operations_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.state <> 'in_flight' THEN
        RAISE EXCEPTION 'delivery operation % ended as % and never changes again', OLD.operation_id, OLD.state
            USING ERRCODE = 'check_violation';
    END IF;
    IF (NEW.environment_uid, NEW.operation_id, NEW.tenant_id, NEW.operation_kind, NEW.revision, NEW.release_id,
        NEW.source_environment_uid, NEW.correlation_id, NEW.created_at)
       IS DISTINCT FROM
       (OLD.environment_uid, OLD.operation_id, OLD.tenant_id, OLD.operation_kind, OLD.revision, OLD.release_id,
        OLD.source_environment_uid, OLD.correlation_id, OLD.created_at) THEN
        RAISE EXCEPTION 'delivery operation % keeps its identity', OLD.operation_id
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;

-- 000104's revision, which records its own append.
CREATE OR REPLACE FUNCTION delivery_record_revision(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_operation_kind TEXT, p_request_digest TEXT, p_snapshot BYTEA)
RETURNS TABLE (replayed BOOLEAN, environment_uid UUID, revision BIGINT, placement_epoch BIGINT,
    cell_id TEXT, operation_id UUID, operation_kind TEXT, request_digest TEXT, snapshot_digest TEXT)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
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

    IF env.inflight_operation_id IS NOT NULL THEN
        RAISE EXCEPTION 'environment % runs operation %', p_environment_uid, env.inflight_operation_id
            USING ERRCODE = 'LD003';
    END IF;
    UPDATE public.delivery_environments e
    SET last_revision = e.last_revision + 1,
        inflight_operation_id = p_operation_id, inflight_operation_kind = p_operation_kind
    WHERE e.environment_uid = env.environment_uid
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

    RETURN QUERY SELECT false, rev.environment_uid, rev.revision, rev.placement_epoch, rev.cell_id,
        rev.operation_id, rev.operation_kind, rev.request_digest, rev.snapshot_digest;
END
$$;

-- 000106's terminal transition, which starts no pending operation.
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
    src  public.delivery_environments;
    k    TEXT;
    ev   BIGINT;
    prev TEXT;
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
    -- The caller decided about one revision: an operation of another is a bug of the caller,
    -- refused before anything is read as decided.
    IF op.revision <> p_expected_revision THEN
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
    UPDATE public.delivery_environments e SET inflight_operation_id = NULL, inflight_operation_kind = NULL
    WHERE e.environment_uid = env.environment_uid;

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
            'status', CASE p_transition WHEN 'succeeded' THEN 'success' ELSE p_transition END,
            'reason_code', NULLIF(p_reason_code, ''),
            'reason', NULLIF(p_reason, ''),
            'occurred_at', to_char(clock_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'))),
        'loop-runtime-api')
    RETURNING id INTO ev;
    PERFORM set_config('app.tenant_id', COALESCE(prev, ''), true);
    UPDATE public.delivery_operations o
    SET state = p_transition, reason_code = p_reason_code, reason = p_reason,
        terminal_event_key = k, terminal_event_id = ev, finished_at = clock_timestamp()
    WHERE o.environment_uid = op.environment_uid AND o.operation_id = op.operation_id;
    RETURN QUERY SELECT 'finished'::text, ev;
END
$$;

-- 000106's settlement, which starts no pending operation.
CREATE OR REPLACE FUNCTION delivery_settle_operation(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID)
RETURNS VOID
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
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
    UPDATE public.delivery_environments e
    SET inflight_operation_id = NULL, inflight_operation_kind = NULL
    WHERE e.environment_uid = env.environment_uid;
END
$$;

-- 000107's cancellation, which knows no pending operation.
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
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'operation % is unknown to environment %', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD030';
    END IF;
    IF env.inflight_operation_id IS DISTINCT FROM p_operation_id THEN
        RETURN QUERY SELECT 'stale'::text, op.operation_id, op.revision, format('the operation ended as %s', op.state);
        RETURN;
    END IF;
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

DROP FUNCTION delivery_request_operation(TEXT, UUID, UUID, TEXT, TEXT, BYTEA, TEXT, UUID, TEXT);
DROP FUNCTION delivery_start_pending_operation(UUID);
DROP FUNCTION delivery_record_operation_end(TEXT, UUID, UUID, TEXT, TEXT, TEXT, UUID);
DROP FUNCTION delivery_append_revision(UUID, UUID, TEXT, TEXT, BYTEA);

DROP TRIGGER delivery_revisions_operation_guard ON delivery_revisions;
DROP FUNCTION delivery_revisions_operation_guard();
ALTER TABLE delivery_environments
    DROP CONSTRAINT delivery_environments_pending_behind_inflight,
    DROP COLUMN pending_operation_id;

DROP INDEX delivery_operations_one_pending;
ALTER TABLE delivery_operations
    DROP CONSTRAINT delivery_operations_operation_id_check,
    DROP CONSTRAINT delivery_operations_pending,
    DROP CONSTRAINT delivery_operations_finished,
    ADD CONSTRAINT delivery_operations_finished
        CHECK ((state = 'in_flight') = (finished_at IS NULL)
               AND (state = 'in_flight') = (terminal_event_key IS NULL)
               AND (state = 'in_flight') = (terminal_event_id IS NULL)),
    DROP CONSTRAINT delivery_operations_state_check,
    ADD CONSTRAINT delivery_operations_state_check
        CHECK (state IN ('in_flight', 'succeeded', 'failed', 'cancelled', 'superseded')),
    DROP COLUMN superseded_by,
    DROP COLUMN pending_snapshot,
    DROP COLUMN request_digest,
    ALTER COLUMN revision SET NOT NULL;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'GRANT EXECUTE ON FUNCTION delivery_settle_operation(TEXT, UUID, UUID) TO loop_runtime_api';
    END IF;
END
$$;

COMMIT;
