-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- replaces function delivery_reason_code_fits from delivery_operations
-- replaces function delivery_operations_guard from delivery_operations
-- replaces function delivery_record_revision from delivery_restore_fence
-- replaces function delivery_finish_operation from delivery_operations
-- replaces function delivery_settle_operation from delivery_operations
-- replaces function delivery_cancel from delivery_decision

-- Operations that wait for their turn (§3.1 of the operator plan, phase 6 of #1062).
--
-- An environment runs one operation at a time. A deploy, rollback or promote asked for
-- while another runs is not refused: delivery_request_operation records it as pending, with
-- the snapshot rendered for it, and answers at once. An environment holds at most one
-- pending operation. A newer request supersedes it: the older one ends as superseded
-- (reason code SUPERSEDED), with its terminal event, and the newer one waits in its place,
-- so the newest request wins.
--
-- The terminal transition starts the pending operation, in its own transaction: when
-- delivery_finish_operation (or delivery_settle_operation) lets the environment admit its
-- next operation, it records the pending one's revision and command at once. So no pending
-- operation waits behind an environment with nothing in flight, and nothing that ends an
-- operation can leave one behind.
--
-- A pending operation holds no revision. It starts on the environment's placement when it
-- starts, not when it was asked for. delivery_request_operation holds its snapshot to the
-- component bound of a revision (000107) when it is asked for, so starting it cannot fail on
-- it. The bound is checked there and not by a constraint, which would make 000107's rollback
-- depend on this migration's table.
--
-- A cancellation of a pending operation ends it as cancelled (CANCELLED_BY_USER), with no
-- revision and no compensation: nothing of it reached a cell.
--
-- Locks: every function here takes the environment's row first (FOR NO KEY UPDATE), so two
-- of them on one environment run one after the other. Under that lock they take operation
-- rows before commands, except the start of an operation, which writes its revision and
-- command before its operation row: no one waits for an operation row while holding a
-- command without holding the environment's row first.
--
-- The start of a pending operation reads it under READ COMMITTED only (LD035): a snapshot
-- taken before the request that left it pending committed would not see it, and would leave
-- it behind an environment that runs nothing. Each terminal transition starts it, so they
-- all run under READ COMMITTED.
--
-- The request role no longer settles an operation (delivery_settle_operation): an
-- operation recorded here ends only through its terminal transition, and the settlement
-- of a bare revision belongs to the outbox's worker.
--
-- The environment's row names the operation that waits for it (pending_operation_id), and a
-- check holds that an environment that runs nothing has none waiting. A call to a function
-- of an older migration that started before this one committed keeps its compiled body,
-- even when it waits for this migration's locks and runs after them (#1573). The check and
-- the guard on delivery_revisions bind that body too: an old settlement or terminal
-- transition that would free an environment holding a pending operation fails, and the
-- worker's next call, through the new body, starts the one that waits; an old revision under
-- the ID of an operation that ended is refused. Under REPEATABLE READ the request that waits
-- updates the environment's row, so the old body that locks it after fails to serialize
-- instead of reading an older snapshot.
--
-- Errors as 000106; delivery_request_operation raises:
--   LD001 the environment is not live in the tenant, or a source is not in it
--   LD002 the operation ID was recorded with another request
--   LD005 a kind other than deploy, rollback or promote
--   LD006 a NULL argument, an empty or long release ID, a source for a kind other than
--         promote or none for a promote, or a long correlation ID
--   LD007 a worker transaction that already holds a row (000098)
--   LD020 the environment recovers from a restore (000104)
-- delivery_record_revision also raises LD002 for the ID of an operation that ended without
-- a revision. The terminal transitions raise LD035 under an isolation other than READ
-- COMMITTED.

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
                RAISE EXCEPTION '000113 could not take the delivery tables alone in 5 minutes'
                    USING ERRCODE = 'lock_not_available';
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
END
$$;

-- A pending operation holds the request it was asked with and its snapshot, and no
-- revision; it keeps the request's digest when it starts or ends, to answer a repetition.
ALTER TABLE delivery_operations
    ALTER COLUMN revision DROP NOT NULL,
    ADD COLUMN request_digest   TEXT CHECK (request_digest ~ '^[0-9a-f]{64}$'),
    ADD COLUMN pending_snapshot BYTEA,
    ADD COLUMN superseded_by    UUID,
    DROP CONSTRAINT delivery_operations_state_check,
    ADD CONSTRAINT delivery_operations_state_check
        CHECK (state IN ('pending', 'in_flight', 'succeeded', 'failed', 'cancelled', 'superseded')),
    DROP CONSTRAINT delivery_operations_finished,
    ADD CONSTRAINT delivery_operations_finished
        CHECK ((state IN ('pending', 'in_flight')) = (finished_at IS NULL)
               AND (state IN ('pending', 'in_flight')) = (terminal_event_key IS NULL)
               AND (state IN ('pending', 'in_flight')) = (terminal_event_id IS NULL)),
-- Only a pending operation holds a snapshot of its own, and it holds no revision; one that
-- ran holds its revision; one superseded never ran; one cancelled ran or did not.
    ADD CONSTRAINT delivery_operations_pending
        CHECK ((state = 'pending') = (pending_snapshot IS NOT NULL)
               AND (state <> 'pending' OR request_digest IS NOT NULL)
               AND (state NOT IN ('pending', 'superseded') OR revision IS NULL)
               AND (state NOT IN ('in_flight', 'succeeded', 'failed') OR revision IS NOT NULL)
               AND (state = 'superseded') = (superseded_by IS NOT NULL)),
-- The ID a revision may not take (000092) is refused before an operation waits with it.
    ADD CONSTRAINT delivery_operations_operation_id_check
        CHECK (operation_id <> '00000000-0000-0000-0000-000000000000');

CREATE UNIQUE INDEX delivery_operations_one_pending ON delivery_operations (environment_uid)
    WHERE state = 'pending';

-- The operation that waits, on the environment's row: whatever frees the environment writes
-- the row this check reads, so no body, old or new, frees it while one waits.
ALTER TABLE delivery_environments
    ADD COLUMN pending_operation_id UUID,
    ADD CONSTRAINT delivery_environments_pending_behind_inflight
        CHECK (pending_operation_id IS NULL OR inflight_operation_id IS NOT NULL);

-- A revision never takes the ID of an operation that ended: one that ended without a
-- revision keeps its ID (LD002, as delivery_record_revision refuses it), and one that ran
-- has its revision already. Only the start of a pending operation records a revision under
-- the ID of an operation row. The insert passes the row security of delivery_revisions
-- under the same tenant or worker scope that delivery_operations grants, so the read below
-- sees the operation whenever the insert is allowed.
CREATE FUNCTION delivery_revisions_operation_guard() RETURNS trigger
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

REVOKE ALL ON FUNCTION delivery_revisions_operation_guard() FROM PUBLIC;
CREATE TRIGGER delivery_revisions_operation_guard BEFORE INSERT ON delivery_revisions
    FOR EACH ROW EXECUTE FUNCTION delivery_revisions_operation_guard();

-- The reason codes of each transition, now with the pending state, which takes none.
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
            'PLATFORM_ERROR')
        WHEN 'cancelled' THEN p_reason_code = 'CANCELLED_BY_USER'
        WHEN 'superseded' THEN p_reason_code = 'SUPERSEDED'
        ELSE false
    END
$$;

-- An operation that ended never changes again and keeps its identity. A pending one moves
-- once: to in flight, taking its revision, or to its end.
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

-- Records the next revision of an environment whose row the caller locked and that runs
-- nothing, with the command that delivers it: the step delivery_record_revision takes after
-- its checks, shared with the start of a pending operation. Not executable by any role.
CREATE FUNCTION delivery_append_revision(p_environment_uid UUID, p_operation_id UUID, p_operation_kind TEXT,
    p_request_digest TEXT, p_snapshot BYTEA)
RETURNS public.delivery_revisions
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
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

-- 000104's body, with the append moved to delivery_append_revision.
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

-- Ends an operation's row with its terminal event, in the caller's transaction, after the
-- caller locked the environment's row and the operation's: writes the event under the key
-- delivery/<environment UUID>/<operation UUID>/<transition> and records the end. Shared by
-- the terminal transition, a supersession and the cancellation of a pending operation. Not
-- executable by any role.
CREATE FUNCTION delivery_record_operation_end(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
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
    PERFORM set_config('app.tenant_id', COALESCE(prev, ''), true);
    UPDATE public.delivery_operations o
    SET state = p_transition, reason_code = p_reason_code, reason = p_reason,
        terminal_event_key = k, terminal_event_id = ev, finished_at = clock_timestamp(),
        pending_snapshot = NULL, superseded_by = p_superseded_by
    WHERE o.environment_uid = op.environment_uid AND o.operation_id = op.operation_id;
    RETURN ev;
END
$$;

-- Starts the environment's pending operation, if it has one, after the caller locked the
-- environment's row and ended the operation in flight: records the operation's revision and
-- command and puts the operation in flight in the environment's place, so the environment
-- never runs nothing while it waits. Returns NULL when none waits; the caller then frees
-- the environment. Not executable by any role.
CREATE FUNCTION delivery_start_pending_operation(p_environment_uid UUID)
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

-- Asks for a deploy, rollback or promote of an environment, in the caller's transaction.
-- Outcomes:
--   started   the environment ran nothing: the operation's revision is recorded and it is
--             in flight
--   pending   the environment runs another operation: this one waits for it, and the one
--             that waited before ended as superseded (superseded_operation_id)
--   replayed  the same operation ID was asked for with the same request: nothing changes,
--             and state says where it stands now
-- The same operation ID with another kind, digest, release or source raises LD002.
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

-- 000106's terminal transition, which now hands the environment to its pending operation, or
-- frees it when none waits, and writes its end through delivery_record_operation_end.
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

-- 000106's settlement, which hands the environment to its pending operation, or frees it when
-- none waits.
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
    IF public.delivery_start_pending_operation(env.environment_uid) IS NULL THEN
        UPDATE public.delivery_environments e
        SET inflight_operation_id = NULL, inflight_operation_kind = NULL
        WHERE e.environment_uid = env.environment_uid;
    END IF;
END
$$;

-- 000107's cancellation, which also ends a pending operation: as cancelled, with its
-- terminal event, and nothing to compensate, since none of it reached a cell.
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

-- Privileges. The request role and the worker ask for operations; the helpers are the
-- schema owner's alone.
REVOKE ALL ON FUNCTION delivery_append_revision(UUID, UUID, TEXT, TEXT, BYTEA),
    delivery_record_operation_end(TEXT, UUID, UUID, TEXT, TEXT, TEXT, UUID),
    delivery_start_pending_operation(UUID),
    delivery_request_operation(TEXT, UUID, UUID, TEXT, TEXT, BYTEA, TEXT, UUID, TEXT)
    FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delivery_request_operation(TEXT, UUID, UUID, TEXT, TEXT, BYTEA, TEXT, UUID, TEXT) TO loop_runtime_worker;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'GRANT EXECUTE ON FUNCTION delivery_request_operation(TEXT, UUID, UUID, TEXT, TEXT, BYTEA, TEXT, UUID, TEXT) TO loop_runtime_api';
        EXECUTE 'REVOKE EXECUTE ON FUNCTION delivery_settle_operation(TEXT, UUID, UUID) FROM loop_runtime_api';
    END IF;
END
$$;

COMMIT;
