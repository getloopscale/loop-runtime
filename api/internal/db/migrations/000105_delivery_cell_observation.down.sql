-- Takes back 000105: the observations and the progress deadline go, and
-- delivery_report_status and delivery_acknowledge_command get 000103's bodies again. What 000105 recorded is the cells'
-- reports and the deadlines' counters, which 000103 has no place for; they are dropped
-- with their columns.
BEGIN;

DROP FUNCTION delivery_report_unobservable(TEXT, UUID, UUID, BIGINT, TEXT);
DROP FUNCTION delivery_observe_cell(TEXT, UUID, BIGINT, FLOAT8);
DROP FUNCTION delivery_report_status(TEXT, UUID, BIGINT, TEXT, BIGINT, BIGINT, BIGINT, BIGINT, BOOLEAN, TEXT, UUID, BIGINT, JSONB);
DROP FUNCTION delivery_component_is_whole(JSONB);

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

-- 000103's acknowledgement, which knows no components.
CREATE OR REPLACE FUNCTION delivery_acknowledge_command(p_cell_id TEXT, p_id UUID, p_claim_id UUID,
    p_resource_uid TEXT, p_generation BIGINT, p_snapshot_digest TEXT)
RETURNS TEXT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    cmd public.delivery_commands;
    st  public.delivery_cell_states;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_acknowledge_command');
    IF num_nulls(p_cell_id, p_id, p_claim_id, p_resource_uid, p_generation, p_snapshot_digest) > 0 THEN
        RAISE EXCEPTION 'delivery_acknowledge_command takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_resource_uid = '' OR octet_length(p_resource_uid) > 128 OR p_generation < 1
       OR p_snapshot_digest !~ '^[0-9a-f]{64}$' THEN
        RAISE EXCEPTION 'delivery_acknowledge_command: an empty UID or one above 128 bytes, a generation below 1, or a digest that is not hex SHA-256'
            USING ERRCODE = 'LD006';
    END IF;
    SELECT * INTO cmd FROM public.delivery_commands c
    WHERE c.id = p_id AND c.cell_id = p_cell_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RETURN 'not_current';
    END IF;
    IF COALESCE(cmd.claim_id = p_claim_id AND cmd.state = 'acknowledged', false) THEN
        IF COALESCE(cmd.acked_resource_uid = p_resource_uid AND cmd.acked_generation = p_generation
                    AND cmd.acked_snapshot_digest = p_snapshot_digest, false) THEN
            RETURN 'replayed';
        END IF;
        RETURN 'not_current';
    END IF;
    IF COALESCE(cmd.claim_id = p_claim_id AND cmd.state = 'blocked', false) THEN
        RETURN 'diverged';
    END IF;
    cmd := public.delivery_current_claim(p_cell_id, p_id, p_claim_id);
    IF cmd.id IS NULL THEN
        RETURN 'not_current';
    END IF;
    IF cmd.kind <> 'apply' THEN
        RETURN 'not_apply';
    END IF;
    IF p_snapshot_digest IS DISTINCT FROM cmd.snapshot_digest THEN
        UPDATE public.delivery_commands c
        SET state = 'blocked', completed_at = clock_timestamp(), updated_at = clock_timestamp(),
            last_error = format('the cell holds digest %s under revision %s, not %s',
                p_snapshot_digest, cmd.revision, cmd.snapshot_digest)
        WHERE c.id = p_id;
        RETURN 'diverged';
    END IF;
    IF EXISTS (SELECT 1 FROM public.delivery_retired_uids r
               WHERE r.environment_uid = cmd.environment_uid AND r.cell_id = cmd.cell_id
                 AND r.resource_uid = p_resource_uid) THEN
        RETURN 'uid_retired';
    END IF;

    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = cmd.environment_uid AND s.cell_id = cmd.cell_id
    FOR UPDATE;
    IF NOT FOUND THEN
        INSERT INTO public.delivery_cell_states (environment_uid, cell_id, tenant_id, acked_resource_uid,
            acked_epoch, acked_revision, updated_at)
        VALUES (cmd.environment_uid, cmd.cell_id, cmd.tenant_id, p_resource_uid,
            cmd.placement_epoch, cmd.revision, clock_timestamp());
    ELSE
        IF st.acked_resource_uid <> p_resource_uid THEN
            INSERT INTO public.delivery_retired_uids (environment_uid, cell_id, tenant_id, resource_uid)
            VALUES (cmd.environment_uid, cmd.cell_id, cmd.tenant_id, st.acked_resource_uid)
            ON CONFLICT DO NOTHING;
        END IF;
        -- The key and the UID move, the version moves and the status of the old key goes
        -- (StatusVersion Ack), even when the key read back is the one held: a status sent
        -- at the old version was read before this acknowledgement.
        UPDATE public.delivery_cell_states s
        SET acked_resource_uid = p_resource_uid, acked_epoch = cmd.placement_epoch,
            acked_revision = cmd.revision, status_version = s.status_version + 1,
            status_uid = NULL, status_epoch = NULL, status_revision = NULL,
            status_generation = NULL, status_observed_generation = NULL, status_ready = false,
            status_digest = NULL, status_received_at = NULL, status_base_version = NULL,
            updated_at = clock_timestamp()
        WHERE s.environment_uid = cmd.environment_uid AND s.cell_id = cmd.cell_id;
    END IF;
    -- The claim stays on the acknowledged command, so the same reply sent again is recognised.
    UPDATE public.delivery_commands c
    SET state = 'acknowledged', acked_resource_uid = p_resource_uid, acked_generation = p_generation,
        acked_snapshot_digest = p_snapshot_digest, completed_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE c.id = p_id;
    RETURN 'acknowledged';
END
$$;

ALTER TABLE delivery_cell_states
    DROP CONSTRAINT delivery_cell_states_progress_counted,
    DROP CONSTRAINT delivery_cell_states_components_with_status,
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
