-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- replaces function delivery_settle_operation from delivery_restore_fence

-- The operations of the delivery path and their terminal transitions (§3.1 of the operator
-- plan, phase 6 of #1062).
--
-- delivery_operations holds each deploy, rollback and promote that recorded a revision
-- through the outbox (000092), from its start to its one terminal transition. An operation
-- names the revision it recorded, the release whose images the revision carries and, for a
-- promote, the environment the release came from.
--
-- delivery_environments.active_revision is the environment's ACTIVE pointer: the revision
-- whose operation succeeded last. It only grows, so no sequence of calls makes an older
-- revision ACTIVE again; a rollback is a new revision with an earlier release.
--
-- delivery_finish_operation is the terminal transition, in one transaction: it moves the
-- pointer on success, records the operation's end with its stable reason code, writes the
-- operation's terminal event to platform_events under the key
-- delivery/<environment UUID>/<operation UUID>/<transition>, and lets the environment admit
-- its next operation. The same transition with the same reason code again returns the
-- recorded end and writes nothing; another transition or reason code raises LD031.
--
-- Who may end an operation. No serving role executes delivery_finish_operation: each
-- terminal decision is a function of its own that holds that decision's rules and calls it
-- (the activation of part (d) of #1094, the failure decision, the cancellation), as the
-- schema's owner. A success also needs the cell's acknowledgement of the revision (LD032).
--
-- Lock order. delivery_finish_operation locks the environment's row first (FOR NO KEY
-- UPDATE, as a revision and a settlement do), then the operation's row. A caller that locks
-- a command or a cell state of the environment before calling it can close a cycle with a
-- revision, which holds the environment's row and waits for the pending command: a caller
-- locks the environment's row first.
--
-- Threat model and errors as in 000092. New errors:
--   LD030 the operation is unknown to the environment
--   LD031 the operation recorded another revision than the caller decided about, or already
--         ended in another transition or with another reason code
--   LD032 a success of a revision the environment's cell has not acknowledged
--   LD033 a settlement of an operation recorded here, which ends only through
--         delivery_finish_operation

BEGIN;

-- The runtime locks an environment's row before it reads its revisions
-- (delivery_record_revision): the migration takes the environments' table first too, so it
-- never holds the revisions' table while a revision waits behind it.
LOCK TABLE delivery_environments IN ACCESS EXCLUSIVE MODE;
LOCK TABLE delivery_revisions IN ACCESS EXCLUSIVE MODE;

-- What an operation must match of the revision it recorded.
ALTER TABLE delivery_revisions
    ADD CONSTRAINT delivery_revisions_operation_revision UNIQUE (environment_uid, revision, operation_id);

-- The reason codes of each transition: the failure codes of events.FailureReason (one closed
-- set for every terminal failure event of the platform), CANCELLED_BY_USER for a
-- cancellation, SUPERSEDED for a supersession, none for a success. A code added in Go is
-- refused here until a migration adds it (TestDeliveryReasonCodesMatchTheSchema).
CREATE FUNCTION delivery_reason_code_fits(p_transition TEXT, p_reason_code TEXT)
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

CREATE TABLE delivery_operations (
    environment_uid        UUID        NOT NULL,
    operation_id           UUID        NOT NULL,
    tenant_id              TEXT        NOT NULL,
    operation_kind         TEXT        NOT NULL CHECK (operation_kind IN ('deploy', 'rollback', 'promote')),
    revision               BIGINT      NOT NULL,
    release_id             TEXT        NOT NULL CHECK (release_id <> '' AND octet_length(release_id) <= 128),
-- The environment a promote takes its release from; NULL for every other kind.
    source_environment_uid UUID,
    correlation_id         TEXT        CHECK (correlation_id IS NULL OR octet_length(correlation_id) <= 128),
    state                  TEXT        NOT NULL DEFAULT 'in_flight'
                           CHECK (state IN ('in_flight', 'succeeded', 'failed', 'cancelled', 'superseded')),
    reason_code            TEXT        NOT NULL DEFAULT '',
    reason                 TEXT        NOT NULL DEFAULT '' CHECK (octet_length(reason) <= 1024),
    terminal_event_key     TEXT,
-- The terminal event's row, returned to a repetition of the end: the console drains and may
-- remove the event, the operation keeps its ID.
    terminal_event_id      BIGINT,
    created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at            TIMESTAMPTZ,
    PRIMARY KEY (environment_uid, operation_id),
    CONSTRAINT delivery_operations_revision
        FOREIGN KEY (environment_uid, revision, operation_id)
        REFERENCES delivery_revisions (environment_uid, revision, operation_id) ON DELETE RESTRICT,
    CONSTRAINT delivery_operations_environment
        FOREIGN KEY (environment_uid, tenant_id) REFERENCES delivery_environments (environment_uid, tenant_id)
        ON DELETE RESTRICT,
    CONSTRAINT delivery_operations_source
        FOREIGN KEY (source_environment_uid, tenant_id) REFERENCES delivery_environments (environment_uid, tenant_id)
        ON DELETE RESTRICT,
    CONSTRAINT delivery_operations_source_of_promote
        CHECK ((operation_kind = 'promote') = (source_environment_uid IS NOT NULL)
               AND source_environment_uid IS DISTINCT FROM environment_uid),
    CONSTRAINT delivery_operations_finished
        CHECK ((state = 'in_flight') = (finished_at IS NULL)
               AND (state = 'in_flight') = (terminal_event_key IS NULL)
               AND (state = 'in_flight') = (terminal_event_id IS NULL)),
-- The reason codes of each transition; a success carries none.
    CONSTRAINT delivery_operations_reason_code CHECK (delivery_reason_code_fits(state, reason_code)
        AND (state <> 'succeeded' OR reason = ''))
);

ALTER TABLE delivery_environments
    ADD COLUMN active_revision BIGINT,
    ADD CONSTRAINT delivery_environments_active_revision
        FOREIGN KEY (environment_uid, active_revision) REFERENCES delivery_revisions (environment_uid, revision)
        ON DELETE RESTRICT;

-- An operation that ended never changes again, and keeps its identity.
CREATE FUNCTION delivery_operations_guard() RETURNS trigger LANGUAGE plpgsql AS $$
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

CREATE TRIGGER delivery_operations_guard BEFORE UPDATE ON delivery_operations
    FOR EACH ROW EXECUTE FUNCTION delivery_operations_guard();

-- The ACTIVE pointer only grows, and is never taken away by an update: an older revision
-- never becomes ACTIVE again.
CREATE FUNCTION delivery_environments_active_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.active_revision IS NOT NULL
       AND (NEW.active_revision IS NULL OR NEW.active_revision < OLD.active_revision) THEN
        RAISE EXCEPTION 'delivery environment % active revision only grows (% to %)',
            OLD.environment_uid, OLD.active_revision, NEW.active_revision USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;

CREATE TRIGGER delivery_environments_active_guard BEFORE UPDATE OF active_revision ON delivery_environments
    FOR EACH ROW EXECUTE FUNCTION delivery_environments_active_guard();

ALTER TABLE delivery_operations ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_operations FORCE ROW LEVEL SECURITY;
CREATE POLICY delivery_operations_tenant_isolation ON delivery_operations
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY delivery_operations_worker_functions ON delivery_operations TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');

-- Starts an operation, in the caller's transaction: records its revision with
-- delivery_record_revision (which locks the environment's row and refuses a second
-- operation in flight) and the operation with it. The same operation ID with the same kind,
-- digest, release and source returns the revision recorded (replayed); any difference
-- raises LD002, as a different request under the same ID.
CREATE FUNCTION delivery_begin_operation(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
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

-- The terminal event type of each kind and transition (§3.1): a promote reports a deploy of
-- its target, and a cancellation is deploy.cancelled whatever the kind.
CREATE FUNCTION delivery_terminal_event_type(p_operation_kind TEXT, p_transition TEXT)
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

-- Ends the operation in flight of the environment, in the caller's transaction. The caller
-- names the revision it decided about (p_expected_revision); the operation's own revision
-- must be it. Outcomes:
--   finished  the operation ended now; event_id is its terminal event
--   replayed  it had ended with the same transition and reason code; nothing changes
-- A success moves the ACTIVE pointer to the operation's revision and needs the revision's
-- acknowledgement in the environment's cell (LD032). A failure or a cancellation keeps the
-- pointer. Either way the environment admits its next operation.
CREATE FUNCTION delivery_finish_operation(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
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

-- delivery_settle_operation (000092, 000098, 000104) ends an operation in flight without a terminal.
-- An operation recorded here ends only through delivery_finish_operation, so settling one is
-- refused (LD033): it would leave it in flight with the environment admitting others, and
-- nothing could end it. A revision recorded with delivery_record_revision alone settles as
-- before.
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

-- Privileges. The request role starts operations under the tenant's scope; no serving role
-- ends one (see the header). The worker reads every operation, as it reads the outbox.
REVOKE ALL ON delivery_operations FROM PUBLIC;
REVOKE ALL ON FUNCTION delivery_begin_operation(TEXT, UUID, UUID, TEXT, TEXT, BYTEA, TEXT, UUID, TEXT),
    delivery_terminal_event_type(TEXT, TEXT), delivery_reason_code_fits(TEXT, TEXT),
    delivery_finish_operation(TEXT, UUID, UUID, BIGINT, TEXT, TEXT, TEXT),
    delivery_operations_guard(), delivery_environments_active_guard()
    FROM PUBLIC;
REVOKE ALL ON delivery_operations FROM loop_runtime_worker;
GRANT SELECT ON delivery_operations TO loop_runtime_worker;
-- A background path starts an operation on the worker pool, as it records a revision there
-- (000092 grants delivery_record_revision to the worker).
GRANT EXECUTE ON FUNCTION delivery_begin_operation(TEXT, UUID, UUID, TEXT, TEXT, BYTEA, TEXT, UUID, TEXT) TO loop_runtime_worker;
CREATE POLICY delivery_operations_worker_cross_tenant ON delivery_operations
    FOR SELECT TO loop_runtime_worker USING (true);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'REVOKE ALL ON delivery_operations FROM loop_console';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'REVOKE ALL ON delivery_operations FROM loop_runtime_api';
        EXECUTE 'GRANT SELECT ON delivery_operations TO loop_runtime_api';
        EXECUTE 'GRANT EXECUTE ON FUNCTION delivery_begin_operation(TEXT, UUID, UUID, TEXT, TEXT, BYTEA, TEXT, UUID, TEXT) TO loop_runtime_api';
    END IF;
END
$$;

COMMIT;
