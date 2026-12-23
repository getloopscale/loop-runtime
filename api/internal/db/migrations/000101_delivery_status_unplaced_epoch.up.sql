-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Once the cell has a binding, a status of a pair the API has not bound, for an epoch this
-- cell never had a command of, is stale and issues no rebind (#1094; formal/delivery/StatusBinding.tla,
-- CheckStaleEpoch and NoRebindFromUnplacedEpoch). Until now the pair was judged first, and
-- such a status issued a rebind of the key the cell last acknowledged. Before the first
-- acknowledgement there is no binding, and a status still answers pair_not_bound without
-- issuing anything, as it did. Only the function's
-- body changes: CREATE OR REPLACE keeps its owner and its grants.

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
        -- A status of an epoch this cell never had a command of is stale and issues
        -- nothing (StatusBinding CheckStaleEpoch): the API never placed that release here,
        -- and a rebind would bind a release no command of the outbox wrote. Every command
        -- of an epoch follows an apply of it, since a rebind carries the key last
        -- acknowledged, so any command of the epoch in this cell places it.
        IF NOT EXISTS (SELECT 1 FROM public.delivery_commands c
                       WHERE c.environment_uid = p_environment_uid AND c.cell_id = p_cell_id
                         AND c.placement_epoch = p_epoch) THEN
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
