-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Goes back to 000099: no revision of kind delete, no confirmation of a retirement. A
-- database where a deletion was recorded holds what 000099 cannot express (an environment
-- that takes no revision, confirmed retirements), so the rollback refuses there, says why,
-- and changes nothing. The forced row security is set aside for that check, as only the
-- owner can.

BEGIN;

ALTER TABLE delivery_environments NO FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_commands NO FORCE ROW LEVEL SECURITY;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM delivery_environments WHERE deleting_revision IS NOT NULL)
       OR EXISTS (SELECT 1 FROM delivery_commands WHERE confirmed_deleted_up_to IS NOT NULL) THEN
        RAISE EXCEPTION '000103 cannot be rolled back: a deletion was recorded, which 000099 cannot express'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
END
$$;
ALTER TABLE delivery_commands FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_environments FORCE ROW LEVEL SECURITY;

DROP FUNCTION delivery_confirm_retirement(TEXT, UUID, UUID, BIGINT);
DROP TRIGGER delivery_environments_deletion_guard ON delivery_environments;
DROP FUNCTION delivery_environments_deletion_guard();

ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_confirmed_covers;
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_acked;
ALTER TABLE delivery_commands DROP COLUMN confirmed_deleted_up_to;
ALTER TABLE delivery_commands
    ADD CONSTRAINT delivery_commands_acked CHECK ((state = 'acknowledged') = (
        acked_resource_uid IS NOT NULL AND acked_record_uid IS NOT NULL AND acked_generation IS NOT NULL
        AND acked_snapshot_digest IS NOT NULL));
ALTER TABLE delivery_environments DROP CONSTRAINT delivery_environments_deleted_after_deleting;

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
    IF NOT FOUND THEN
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

ALTER TABLE delivery_environments DROP COLUMN deleting_revision;

COMMIT;
