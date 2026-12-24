-- Takes back 000105: the observations and the progress deadline go, and
-- delivery_report_status gets 000103's body again. What 000105 recorded is the cells'
-- reports and the deadlines' counters, which 000103 has no place for; they are dropped
-- with their columns.
BEGIN;

DROP FUNCTION delivery_report_unobservable(TEXT, UUID, UUID, BIGINT, TEXT);
DROP FUNCTION delivery_observe_cell(TEXT, UUID, BIGINT, FLOAT8);
DROP FUNCTION delivery_report_status(TEXT, UUID, BIGINT, TEXT, BIGINT, BIGINT, BIGINT, BIGINT, BOOLEAN, TEXT, UUID, BIGINT, JSONB, FLOAT8);

CREATE FUNCTION delivery_report_status(p_cell_id TEXT, p_environment_uid UUID, p_version BIGINT,
    p_resource_uid TEXT, p_epoch BIGINT, p_revision BIGINT, p_generation BIGINT,
    p_observed_generation BIGINT, p_ready BOOLEAN, p_snapshot_digest TEXT)
RETURNS TEXT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    st public.delivery_cell_states;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_report_status');
    IF num_nulls(p_cell_id, p_environment_uid, p_version, p_resource_uid, p_epoch, p_revision,
                 p_generation, p_observed_generation, p_ready, p_snapshot_digest) > 0 THEN
        RAISE EXCEPTION 'delivery_report_status takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    -- Version 0 is what delivery_status_versions returns before the first acknowledgement;
    -- a status at it is stale, not malformed.
    IF p_resource_uid = '' OR octet_length(p_resource_uid) > 128 OR p_version < 0 OR p_epoch < 1
       OR p_revision < 1 OR p_generation < 1 OR p_observed_generation < 0
       OR p_snapshot_digest !~ '^[0-9a-f]{64}$' THEN
        RAISE EXCEPTION 'delivery_report_status: an empty UID or one above 128 bytes, a version below 0, an epoch, revision or generation below 1, an observed generation below 0, or a digest that is not hex SHA-256'
            USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id
    FOR UPDATE;
    IF NOT FOUND OR st.status_version <> p_version OR st.acked_revision <> p_revision THEN
        RETURN 'stale';
    END IF;
    -- The revision stands for the manifests: the key's apply was acknowledged with them.
    -- This lookup also holds the epoch (StatusVersion CheckEpoch): a revision has one epoch
    -- (the primary key of delivery_revisions, which delivery_commands_revision references),
    -- so an acknowledged command of (p_epoch, p_revision) exists only when p_epoch is the
    -- acknowledged epoch of the revision acknowledged above.
    IF NOT EXISTS (SELECT 1 FROM public.delivery_commands c
                   WHERE c.environment_uid = p_environment_uid AND c.cell_id = p_cell_id
                     AND c.placement_epoch = p_epoch AND c.revision = p_revision
                     AND c.kind = 'apply' AND c.state = 'acknowledged'
                     AND c.snapshot_digest = p_snapshot_digest) THEN
        RETURN 'stale';
    END IF;
    IF (st.status_uid, st.status_generation, st.status_observed_generation, st.status_ready, st.status_digest)
       IS NOT DISTINCT FROM (p_resource_uid, p_generation, p_observed_generation, p_ready, p_snapshot_digest) THEN
        RETURN 'unchanged';
    END IF;
    UPDATE public.delivery_cell_states s
    SET status_version = s.status_version + 1, status_uid = p_resource_uid, status_epoch = p_epoch,
        status_revision = p_revision, status_generation = p_generation,
        status_observed_generation = p_observed_generation, status_ready = p_ready,
        status_digest = p_snapshot_digest, status_received_at = clock_timestamp(),
        status_base_version = p_version, updated_at = clock_timestamp()
    WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id;
    RETURN 'accepted';
END
$$;
REVOKE ALL ON FUNCTION delivery_report_status(TEXT, UUID, BIGINT, TEXT, BIGINT, BIGINT, BIGINT, BIGINT, BOOLEAN, TEXT)
    FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delivery_report_status(TEXT, UUID, BIGINT, TEXT, BIGINT, BIGINT, BIGINT, BIGINT, BOOLEAN, TEXT)
    TO loop_runtime_worker;

ALTER TABLE delivery_cell_states
    DROP CONSTRAINT delivery_cell_states_progress_counted,
    DROP CONSTRAINT delivery_cell_states_unobservable_reason,
    DROP CONSTRAINT delivery_cell_states_unobservable_whole,
    DROP CONSTRAINT delivery_cell_states_components_array,
    DROP COLUMN progress_counted_at, DROP COLUMN progress_counted_seq,
    DROP COLUMN progress_counted_session, DROP COLUMN progress_consumed,
    DROP COLUMN progress_operation_id, DROP COLUMN unobservable_reason,
    DROP COLUMN unobservable_seq, DROP COLUMN unobservable_session,
    DROP COLUMN status_components;

DROP TABLE delivery_cell_observation_sessions;
DROP TABLE delivery_cell_observations;

COMMIT;
