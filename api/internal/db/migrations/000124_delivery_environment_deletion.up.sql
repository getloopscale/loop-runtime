-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The deletion of an environment through the delivery outbox (#1247, plan section 6.4;
-- formal/delivery/DeliveryProtocol.tla Delete and ConfirmDeleted).
--
-- delivery_record_deletion records one deletion per environment, in one transaction under
-- the environment's row: every operation that has not ended ends as cancelled
-- (ENVIRONMENT_DELETED, with its terminal event), the pending ones before the one in flight
-- or starting (formal/delivery/PendingConfiguration.tla Delete), the deletion gets the environment's next revision, every
-- pending command of the environment is superseded, and every cell that may hold the
-- environment gets a retire command and a pending deletion at the deletion's key. A cell
-- may hold the environment when it is the environment's cell or had any command of it: a
-- command superseded after it was claimed may still have been written (NoForgottenCell).
-- From then on the environment records no other revision and takes no workflow request (LD040).
--
-- A cell confirms its retirement with delivery_confirm_retirement, under the current claim
-- of its retire command, once it proved the environment absent and recorded its tomb. The
-- pending deletion of the cell ends only on a command at its key or newer, and the cell's
-- state of the environment goes with it: a later status is stale. The last one to
-- end marks the environment deleted, clears its active revision and writes
-- environment.deleted, under a key of its own, so the event is written once.
--
-- A restore supersedes every pending command (000104), the deletion's retirements included:
-- the end of recovery, which does not exist yet, has to send them again.
--
-- Nothing here waits on time: a cell that never confirms keeps the deletion pending, with
-- its pending deletion visible in delivery_deletion_cells.
BEGIN;

-- All the tables the deletion writes or reads, at once and without waiting while holding
-- any (000107): taking them one by one could close a cycle with an outbox call in flight.
DO $$
DECLARE
    deadline TIMESTAMPTZ := clock_timestamp() + interval '5 minutes';
BEGIN
    LOOP
        BEGIN
            LOCK TABLE delivery_environments, delivery_revisions, delivery_commands, delivery_cell_states,
                delivery_operations, workflow_runs, cells IN ACCESS EXCLUSIVE MODE NOWAIT;
            EXIT;
        EXCEPTION WHEN lock_not_available THEN
            IF clock_timestamp() > deadline THEN
                RAISE EXCEPTION 'the migration of the environment deletion could not take the delivery tables alone in 5 minutes'
                    USING ERRCODE = 'lock_not_available';
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
END
$$;

-- A retirement is confirmed by the cell's cleanup, not by a read-back of a release: it
-- names no resource UID, generation or digest. An apply is acknowledged with all three, as
-- before.
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_acked;
ALTER TABLE delivery_commands ADD CONSTRAINT delivery_commands_acked CHECK (
    CASE kind
        WHEN 'apply' THEN (state = 'acknowledged') = (acked_resource_uid IS NOT NULL
            AND acked_generation IS NOT NULL AND acked_snapshot_digest IS NOT NULL)
        ELSE acked_resource_uid IS NULL AND acked_generation IS NULL AND acked_snapshot_digest IS NULL
    END);

CREATE TABLE delivery_deletions (
    environment_uid   UUID        PRIMARY KEY,
    tenant_id         TEXT        NOT NULL,
    operation_id      UUID        NOT NULL,
    revision          BIGINT      NOT NULL,
    placement_epoch   BIGINT      NOT NULL,
    requested_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at      TIMESTAMPTZ,
    terminal_event_id BIGINT,
    CONSTRAINT delivery_deletions_completed CHECK ((completed_at IS NULL) = (terminal_event_id IS NULL)),
    CONSTRAINT delivery_deletions_revision
        FOREIGN KEY (environment_uid, revision, operation_id)
        REFERENCES delivery_revisions (environment_uid, revision, operation_id) ON DELETE RESTRICT,
    CONSTRAINT delivery_deletions_environment
        FOREIGN KEY (environment_uid, tenant_id) REFERENCES delivery_environments (environment_uid, tenant_id)
        ON DELETE RESTRICT
);

CREATE TABLE delivery_deletion_cells (
    environment_uid UUID        NOT NULL REFERENCES delivery_deletions (environment_uid) ON DELETE RESTRICT,
    cell_id         TEXT        NOT NULL REFERENCES cells (cell_id) ON DELETE RESTRICT,
    tenant_id       TEXT        NOT NULL,
    placement_epoch BIGINT      NOT NULL,
    revision        BIGINT      NOT NULL,
    confirmed_at    TIMESTAMPTZ,
    PRIMARY KEY (environment_uid, cell_id)
);
CREATE INDEX delivery_deletion_cells_pending ON delivery_deletion_cells (environment_uid) WHERE confirmed_at IS NULL;

ALTER TABLE delivery_deletions ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_deletions FORCE ROW LEVEL SECURITY;
CREATE POLICY delivery_deletions_tenant_isolation ON delivery_deletions
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY delivery_deletions_worker_functions ON delivery_deletions TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');
ALTER TABLE delivery_deletion_cells ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_deletion_cells FORCE ROW LEVEL SECURITY;
CREATE POLICY delivery_deletion_cells_tenant_isolation ON delivery_deletion_cells
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY delivery_deletion_cells_worker_functions ON delivery_deletion_cells TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');
-- The worker reads every tenant's deletions, as it reads their revisions and commands.
CREATE POLICY delivery_deletions_worker_cross_tenant ON delivery_deletions FOR SELECT TO loop_runtime_worker
    USING (true);
CREATE POLICY delivery_deletion_cells_worker_cross_tenant ON delivery_deletion_cells FOR SELECT TO loop_runtime_worker
    USING (true);

-- The cancellation of an operation by the deletion of its environment.
-- replaces function delivery_reason_code_fits from delivery_configuration_operations
CREATE OR REPLACE FUNCTION delivery_reason_code_fits(p_transition TEXT, p_reason_code TEXT)
RETURNS BOOLEAN
LANGUAGE sql IMMUTABLE STRICT
SET search_path = pg_catalog, pg_temp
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

-- A deleted environment holds no active revision: the pointer goes when the last cell
-- confirms (GoneClearsActive). Otherwise it only grows.
-- replaces function delivery_environments_active_guard from delivery_operations
CREATE OR REPLACE FUNCTION delivery_environments_active_guard() RETURNS trigger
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
DROP TRIGGER delivery_environments_active_guard ON delivery_environments;
-- replaces trigger delivery_environments_active_guard on delivery_environments from delivery_operations
CREATE TRIGGER delivery_environments_active_guard
    BEFORE UPDATE OF active_revision, deleted_at ON delivery_environments
    FOR EACH ROW EXECUTE FUNCTION delivery_environments_active_guard();

-- No revision after the deletion's: whatever path records one (a new operation, an
-- operation that waited for its turn) is refused under the environment's row, which every
-- writer of a revision holds.
CREATE FUNCTION delivery_revisions_after_deletion() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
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
CREATE TRIGGER delivery_revisions_after_deletion BEFORE INSERT ON delivery_revisions
    FOR EACH ROW EXECUTE FUNCTION delivery_revisions_after_deletion();

-- No operation is asked for after the deletion either: a change of configuration, or a
-- deploy that waits for its turn, records an operation before any revision, and would wait
-- for a revision the trigger above refuses. delivery_request_operation holds the
-- environment's row while it inserts, which the deletion's FOR NO KEY UPDATE excludes.
CREATE FUNCTION delivery_operations_after_deletion() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.delivery_deletions d WHERE d.environment_uid = NEW.environment_uid) THEN
        RAISE EXCEPTION 'delivery environment % is being deleted: no operation after its deletion', NEW.environment_uid
            USING ERRCODE = 'LD040';
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER delivery_operations_after_deletion BEFORE INSERT ON delivery_operations
    FOR EACH ROW EXECUTE FUNCTION delivery_operations_after_deletion();

-- No workflow run is requested after the deletion either: a start or a retry (000109)
-- records no revision, so the trigger above does not see it. Both carry their operation and
-- hold the environment's row (FOR SHARE) while they insert, which the deletion's FOR NO KEY
-- UPDATE excludes, so the check reads the deletion once it committed. The next stage that
-- workflow_run_decide inserts when a stage succeeds carries no operation and is let through:
-- refusing it would roll back the cell's report that ended the stage, and the deletion's
-- worker step cancels every open run, that one included, before the cells retire.
CREATE FUNCTION delivery_deletion_blocks_workflow_runs() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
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
CREATE TRIGGER delivery_deletion_blocks_workflow_runs BEFORE INSERT ON workflow_runs
    FOR EACH ROW EXECUTE FUNCTION delivery_deletion_blocks_workflow_runs();

-- A retirement of a deletion ends only by its confirmation: failing it would leave the
-- cell's pending deletion with no command to end it, and the environment never deleted. The
-- agent defers it instead, and it is handed out again.
CREATE FUNCTION delivery_commands_retirement_not_failed() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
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
CREATE TRIGGER delivery_commands_retirement_not_failed BEFORE UPDATE OF state ON delivery_commands
    FOR EACH ROW WHEN (NEW.kind = 'retire' AND NEW.state = 'failed' AND OLD.state <> 'failed')
    EXECUTE FUNCTION delivery_commands_retirement_not_failed();

CREATE FUNCTION delivery_record_deletion(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_request_digest TEXT)
RETURNS TABLE (replayed BOOLEAN, environment_uid UUID, revision BIGINT, placement_epoch BIGINT,
    operation_id UUID, completed BOOLEAN)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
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
$$;

-- delivery_confirm_retirement answers acknowledged, replayed, not_current or not_retire.
CREATE FUNCTION delivery_confirm_retirement(p_cell_id TEXT, p_id UUID, p_claim_id UUID)
RETURNS TEXT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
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

REVOKE ALL ON delivery_deletions, delivery_deletion_cells FROM PUBLIC;
REVOKE ALL ON delivery_deletions, delivery_deletion_cells FROM loop_runtime_worker;
GRANT SELECT ON delivery_deletions, delivery_deletion_cells TO loop_runtime_worker;
REVOKE ALL ON FUNCTION delivery_record_deletion(TEXT, UUID, UUID, TEXT),
    delivery_confirm_retirement(TEXT, UUID, UUID),
    delivery_revisions_after_deletion(),
    delivery_operations_after_deletion(),
    delivery_commands_retirement_not_failed(),
    delivery_deletion_blocks_workflow_runs()
    FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delivery_record_deletion(TEXT, UUID, UUID, TEXT),
    delivery_confirm_retirement(TEXT, UUID, UUID)
    TO loop_runtime_worker;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'REVOKE ALL ON delivery_deletions, delivery_deletion_cells FROM loop_console';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'REVOKE ALL ON delivery_deletions, delivery_deletion_cells FROM loop_runtime_api';
        EXECUTE 'GRANT SELECT ON delivery_deletions, delivery_deletion_cells TO loop_runtime_api';
    END IF;
END
$$;

COMMIT;
