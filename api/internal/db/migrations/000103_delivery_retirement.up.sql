-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Deletion of an environment across its cells (phase 6 of #1062, section 6.4 of the
-- operator delivery plan; formal/delivery/DeliveryProtocol.tla Delete and ConfirmDeleted).
--
-- A revision of kind delete supersedes every pending command of the environment and
-- records one retire command for each cell that may hold the environment: its current
-- cell and every cell a command was ever recorded for, a move's origin among them. A
-- deletion is final: delivery_record_revision refuses any revision after it (LD008), and
-- delivery_report_status takes no status of it, so no rebind is issued into a cell being
-- cleaned.
--
-- A retire command is confirmed by its cleanup, never by an acknowledgement:
-- delivery_confirm_retirement takes the cell's tomb (the epoch its EnvironmentRegistration
-- records as deleted up to), under the command's current claim, and confirms only a tomb
-- at or above the command's epoch (CheckConfirmCoversKey). The epoch alone is the key: a
-- cell holds content of an epoch above its tomb only after the environment came back to
-- it, at a newer epoch, so a tomb at the command's epoch covers everything the cell held
-- under it. The environment gets deleted_at, and its deletion leaves flight, only with the
-- confirmation of the last pending retirement of the deletion (CheckAllCellsConfirmed).
-- No deadline decides any of it: a cell that never confirms keeps the deletion pending.
--
-- Lock order. delivery_confirm_retirement takes the environment's row FOR NO KEY UPDATE,
-- then the command FOR UPDATE, the order of delivery_record_revision (row, then the
-- commands it supersedes) and of delivery_report_status (row FOR SHARE, then the command).
-- delivery_acknowledge_command takes a command and never waits for the row (000099), so no
-- function of the outbox waits for a row while it holds a command another waits for in the
-- other order.
--
-- Threat model and trust boundary, as in 000092 and 000093: a cell that lies can only
-- confirm the deletion of its own environments, which removes nothing in the API but the
-- pending entry; the tomb it reports is the cell's own record.

BEGIN;

ALTER TABLE delivery_environments
    ADD COLUMN deleting_revision BIGINT CHECK (deleting_revision >= 1),
    ADD CONSTRAINT delivery_environments_deleted_after_deleting
        CHECK (deleted_at IS NULL OR deleting_revision IS NOT NULL);

-- A deletion, once recorded, is never taken back, and neither is deleted_at.
CREATE FUNCTION delivery_environments_deletion_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.deleting_revision IS NOT NULL AND NEW.deleting_revision IS DISTINCT FROM OLD.deleting_revision THEN
        RAISE EXCEPTION 'delivery environment % is being deleted since revision % and keeps it',
            OLD.environment_uid, OLD.deleting_revision USING ERRCODE = 'check_violation';
    END IF;
    IF OLD.deleted_at IS NOT NULL AND NEW.deleted_at IS DISTINCT FROM OLD.deleted_at THEN
        RAISE EXCEPTION 'delivery environment % was deleted and stays deleted', OLD.environment_uid
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER delivery_environments_deletion_guard BEFORE UPDATE ON delivery_environments
    FOR EACH ROW EXECUTE FUNCTION delivery_environments_deletion_guard();

-- A confirmed retirement records the tomb it was confirmed by; an acknowledged apply or
-- rebind records what it read back, as before.
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_acked;
ALTER TABLE delivery_commands
    ADD COLUMN confirmed_deleted_up_to BIGINT,
    ADD CONSTRAINT delivery_commands_acked CHECK (
        (state = 'acknowledged' AND kind <> 'retire') = (
            acked_resource_uid IS NOT NULL AND acked_record_uid IS NOT NULL AND acked_generation IS NOT NULL
            AND acked_snapshot_digest IS NOT NULL)
        AND (state = 'acknowledged' AND kind = 'retire') = (confirmed_deleted_up_to IS NOT NULL)),
    ADD CONSTRAINT delivery_commands_confirmed_covers
        CHECK (confirmed_deleted_up_to IS NULL OR confirmed_deleted_up_to >= placement_epoch);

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
    -- What the outbox carries: each kind but delete delivers the whole revision to the
    -- environment's cell, and a delete retires the environment from every cell that may
    -- hold it. A compensation must restore what was ACTIVE before the operation it
    -- cancels (the model's CommitCancel), which the outbox cannot know yet.
    IF p_operation_kind NOT IN ('deploy', 'rollback', 'promote', 'scale',
        'domain', 'pause', 'resume', 'remove_app', 'run_definition', 'delete') THEN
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

    -- A deletion is final: nothing is recorded after it (DeliveryProtocol: every
    -- operation needs ~desired.deleting). A replay of the deletion itself was answered
    -- above.
    IF env.deleting_revision IS NOT NULL THEN
        RAISE EXCEPTION 'delivery environment % is being deleted since revision %', p_environment_uid,
            env.deleting_revision USING ERRCODE = 'LD008';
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

    IF p_operation_kind = 'delete' THEN
        -- Every pending command of the environment, in any cell, is older than the
        -- deletion and is never handed out again: an apply, a rebind, and the retirement
        -- a move left pending, which the deletion's retirement of the same cell replaces
        -- (DeliveryProtocol Delete; OnePendingPerCell). The deletion's retirement covers
        -- every epoch up to its own.
        UPDATE public.delivery_commands c
        SET state = 'superseded', completed_at = clock_timestamp(), updated_at = clock_timestamp()
        WHERE c.environment_uid = env.environment_uid AND c.state = 'pending';
        -- One retirement per cell that may hold the environment: the current cell and
        -- every cell any command was ever recorded for. A cell that holds nothing records
        -- the tomb and confirms.
        UPDATE public.delivery_environments e SET deleting_revision = env.last_revision
        WHERE e.environment_uid = env.environment_uid;
        INSERT INTO public.delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
            revision_cell_id, kind, snapshot_digest, next_attempt_at)
        SELECT env.tenant_id, env.environment_uid, cells.cell_id, env.placement_epoch, env.last_revision,
            env.cell_id, 'retire', rev.snapshot_digest, clock_timestamp()
        FROM (SELECT env.cell_id AS cell_id
              UNION
              SELECT c.cell_id FROM public.delivery_commands c
              WHERE c.environment_uid = env.environment_uid) cells;
    ELSE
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
    END IF;

    RETURN QUERY SELECT false, rev.environment_uid, rev.revision, rev.placement_epoch, rev.cell_id,
        rev.operation_id, rev.operation_kind, rev.request_digest, rev.snapshot_digest;
END
$$;

CREATE OR REPLACE FUNCTION delivery_report_status(p_cell_id TEXT, p_environment_uid UUID, p_resource_uid TEXT,
    p_record_uid TEXT, p_seq BIGINT, p_epoch BIGINT, p_revision BIGINT, p_generation BIGINT,
    p_observed_generation BIGINT, p_ready BOOLEAN, p_snapshot_digest TEXT)
RETURNS TEXT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    env public.delivery_environments;
    cmd public.delivery_commands;
    st  public.delivery_cell_states;
    rev public.delivery_revisions;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_report_status');
    IF num_nulls(p_cell_id, p_environment_uid, p_resource_uid, p_record_uid, p_seq, p_epoch, p_revision,
                 p_generation, p_observed_generation, p_ready, p_snapshot_digest) > 0 THEN
        RAISE EXCEPTION 'delivery_report_status takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_resource_uid = '' OR p_record_uid = '' OR octet_length(p_resource_uid) > 128
       OR octet_length(p_record_uid) > 128 OR p_seq < 1 OR p_epoch < 1 OR p_revision < 1
       OR p_snapshot_digest !~ '^[0-9a-f]{64}$' THEN
        RAISE EXCEPTION 'delivery_report_status: an empty UID or one above 128 bytes, a sequence, epoch or revision below 1, or a digest that is not hex SHA-256'
            USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.environment_uid = p_environment_uid
    FOR SHARE;
    -- An environment being deleted takes no status: none can be accepted, and none
    -- may issue a rebind, whose agent would create a record in a cell being cleaned.
    IF NOT FOUND OR env.deleting_revision IS NOT NULL THEN
        RETURN 'stale';
    END IF;
    -- FOR KEY SHARE waits for an acknowledgement of the command (FOR UPDATE) and lets the
    -- outbox's own updates of a pending command through.
    SELECT * INTO cmd FROM public.delivery_commands c
    WHERE c.environment_uid = p_environment_uid AND c.cell_id = p_cell_id
      AND c.placement_epoch = p_epoch AND c.revision = p_revision AND c.kind = 'apply'
    FOR KEY SHARE;
    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RETURN 'not_bound';
    END IF;

    -- The pair first (StatusBinding RequestRebind): a new record starts its count low, and
    -- must reach the rebind whatever was accepted under the record it replaces.
    IF (p_resource_uid, p_record_uid) IS DISTINCT FROM (st.bound_uid, st.bound_record_uid) THEN
        IF EXISTS (SELECT 1 FROM public.delivery_retired_uids r
                   WHERE r.environment_uid = p_environment_uid AND r.cell_id = p_cell_id
                     AND r.resource_uid = p_resource_uid)
           OR EXISTS (SELECT 1 FROM public.delivery_retired_records r
                      WHERE r.environment_uid = p_environment_uid AND r.cell_id = p_cell_id
                        AND r.record_uid = p_record_uid) THEN
            RETURN 'stale';
        END IF;
        -- A pending apply keeps its intent, and its acknowledgement binds (CheckNoPending).
        IF EXISTS (SELECT 1 FROM public.delivery_commands c
                   WHERE c.environment_uid = p_environment_uid AND c.cell_id = p_cell_id
                     AND c.state = 'pending') THEN
            RETURN 'not_bound';
        END IF;
        -- The rebind carries the key the cell last acknowledged: an apply of this cell's
        -- revision, which the revision's row always holds (STRICT raises otherwise).
        SELECT * INTO STRICT rev FROM public.delivery_revisions r
        WHERE r.environment_uid = p_environment_uid AND r.revision = st.acked_revision;
        INSERT INTO public.delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
            revision_cell_id, kind, snapshot_digest, target_resource_uid, target_record_uid, next_attempt_at)
        VALUES (rev.tenant_id, p_environment_uid, p_cell_id, rev.placement_epoch, rev.revision,
            rev.cell_id, 'rebind', rev.snapshot_digest, p_resource_uid, p_record_uid, clock_timestamp());
        RETURN 'rebind_issued';
    END IF;
    IF st.accepted_seq >= p_seq THEN
        RETURN 'stale';
    END IF;
    IF cmd.id IS NULL THEN
        RETURN 'stale';
    END IF;
    IF cmd.state = 'pending' THEN
        IF cmd.snapshot_digest = p_snapshot_digest THEN
            RETURN 'ahead';
        END IF;
        RETURN 'stale';
    END IF;
    IF NOT COALESCE(cmd.state = 'acknowledged' AND cmd.snapshot_digest = p_snapshot_digest
                    AND st.acked_epoch = p_epoch, false) THEN
        RETURN 'stale';
    END IF;
    UPDATE public.delivery_cell_states s
    SET accepted_seq = p_seq, status_uid = p_resource_uid, status_record_uid = p_record_uid,
        status_epoch = p_epoch, status_revision = p_revision, status_generation = p_generation,
        status_observed_generation = p_observed_generation, status_ready = p_ready,
        status_digest = p_snapshot_digest, status_received_at = clock_timestamp(),
        updated_at = clock_timestamp()
    WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id;
    RETURN 'accepted';
END
$$;


CREATE OR REPLACE FUNCTION delivery_settle_operation(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID)
RETURNS VOID
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_settle_operation');
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id) > 0 THEN
        RAISE EXCEPTION 'delivery_settle_operation takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    -- A deletion leaves flight only with the confirmation of its last retirement
    -- (delivery_confirm_retirement): nothing else may end it.
    IF EXISTS (SELECT 1 FROM public.delivery_environments e
               WHERE e.tenant_id = p_tenant_id AND e.environment_uid = p_environment_uid
                 AND e.deleting_revision IS NOT NULL) THEN
        RAISE EXCEPTION 'delivery environment % is being deleted; its cells end the deletion', p_environment_uid
            USING ERRCODE = 'LD008';
    END IF;
    UPDATE public.delivery_environments e
    SET inflight_operation_id = NULL, inflight_operation_kind = NULL
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = p_environment_uid
      AND e.inflight_operation_id = p_operation_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'operation % is not in flight in environment %', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD004';
    END IF;
END
$$;

-- Confirms a retire command by the cleanup it ordered (DeliveryProtocol ConfirmDeleted).
-- Outcomes:
--   confirmed    the retirement is confirmed; other retirements of the deletion are pending
--   deleted      the retirement was the last pending one of the deletion: the environment
--                is deleted and its deletion left flight, in this statement
--   replayed     the same tomb was already recorded under this claim
--   not_current  the claim is not the current, unexpired claim of a pending command of the
--                cell (an expired one is dropped for good)
--   not_retire   the command is an apply or a rebind, which an acknowledgement confirms
--   not_cleaned  the tomb is below the command's epoch: the cell has not deleted what the
--                command covers, and the command stays pending
-- Like every function the worker executes, it starts with delivery_worker_call_alone.
CREATE FUNCTION delivery_confirm_retirement(p_cell_id TEXT, p_id UUID, p_claim_id UUID, p_deleted_up_to BIGINT)
RETURNS TEXT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    env_uid UUID;
    env     public.delivery_environments;
    cmd     public.delivery_commands;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_confirm_retirement');
    IF num_nulls(p_cell_id, p_id, p_claim_id, p_deleted_up_to) > 0 THEN
        RAISE EXCEPTION 'delivery_confirm_retirement takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_deleted_up_to < 1 THEN
        RAISE EXCEPTION 'delivery_confirm_retirement: a tomb below epoch 1' USING ERRCODE = 'LD006';
    END IF;
    -- The environment's row first, then the command (the lock order above). The command's
    -- environment never changes (delivery_commands_guard), so reading it unlocked is safe.
    SELECT c.environment_uid INTO env_uid FROM public.delivery_commands c
    WHERE c.id = p_id AND c.cell_id = p_cell_id;
    IF NOT FOUND THEN
        RETURN 'not_current';
    END IF;
    SELECT * INTO STRICT env FROM public.delivery_environments e
    WHERE e.environment_uid = env_uid
    FOR NO KEY UPDATE;
    SELECT * INTO STRICT cmd FROM public.delivery_commands c
    WHERE c.id = p_id
    FOR UPDATE;
    IF COALESCE(cmd.claim_id = p_claim_id AND cmd.state = 'acknowledged', false) THEN
        IF cmd.confirmed_deleted_up_to = p_deleted_up_to THEN
            RETURN 'replayed';
        END IF;
        RETURN 'not_current';
    END IF;
    cmd := public.delivery_current_claim(p_cell_id, p_id, p_claim_id);
    IF cmd.id IS NULL THEN
        RETURN 'not_current';
    END IF;
    IF cmd.kind <> 'retire' THEN
        RETURN 'not_retire';
    END IF;
    IF p_deleted_up_to < cmd.placement_epoch THEN
        RETURN 'not_cleaned';
    END IF;
    UPDATE public.delivery_commands c
    SET state = 'acknowledged', confirmed_deleted_up_to = p_deleted_up_to,
        completed_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE c.id = p_id;
    IF env.deleting_revision IS DISTINCT FROM cmd.revision
       OR EXISTS (SELECT 1 FROM public.delivery_commands c
                  WHERE c.environment_uid = env.environment_uid AND c.revision = env.deleting_revision
                    AND c.kind = 'retire' AND c.state <> 'acknowledged') THEN
        RETURN 'confirmed';
    END IF;
    UPDATE public.delivery_environments e
    SET deleted_at = clock_timestamp(), inflight_operation_id = NULL, inflight_operation_kind = NULL
    WHERE e.environment_uid = env.environment_uid;
    RETURN 'deleted';
END
$$;

REVOKE ALL ON FUNCTION delivery_confirm_retirement(TEXT, UUID, UUID, BIGINT),
    delivery_environments_deletion_guard() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delivery_confirm_retirement(TEXT, UUID, UUID, BIGINT) TO loop_runtime_worker;

COMMIT;
