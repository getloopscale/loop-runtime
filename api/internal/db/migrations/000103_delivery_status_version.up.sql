-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- replaces function delivery_commands_guard from delivery_status_binding
-- replaces function delivery_acknowledge_command from delivery_status_binding
-- replaces function delivery_report_status from delivery_status_binding

-- Statuses ordered by a version the outbox keeps (#1094, phase 5 of #1062;
-- formal/delivery/StatusVersion.tla).
--
-- 000099 ordered an environment's statuses by a sequence the cell kept in a durable record
-- (the EnvironmentStatusRecord), and bound the pair (release UID, record UID) through
-- acknowledgements and rebind commands. That goes. The outbox keeps one counter per
-- environment and cell, the status version, which moves on every acknowledgement and on
-- every accepted status. The agent gets the version, reads the release after it, and sends
-- the status with the version it got: the outbox accepts it only at that version
-- (compare and set), for the acknowledged key and with the acknowledged command's digest,
-- and only when it differs from the status it holds. So a status read before an
-- acknowledgement, or before another accepted status, never lands: whatever the outbox
-- holds was read after everything it replaced (StatusVersion NeverOlder and
-- AcceptedOfAckedKey). The release UID is no longer part of the order: a UID never comes
-- back, and the acknowledgement records the one it read back, for the activation to
-- compare (StatusVersion ActivatedOnAckedUID, part (d) of #1094).
--
-- What changes from 000099:
--   - the rebind command, its targets, the record UID of an acknowledgement and the
--     retired records are dropped; retired release UIDs stay;
--   - delivery_cell_states drops the bound pair, the binding generation, the accepted
--     sequence and the record of the status, renames bound_uid to acked_resource_uid, and
--     gains status_version; a status it holds is always of the acknowledged key, which a
--     constraint now says;
--   - delivery_acknowledge_command takes no record UID, and moves the version and drops the
--     status on every acknowledgement;
--   - delivery_report_status takes the version instead of the record UID and the sequence;
--   - delivery_status_versions returns the versions of a cell's environments.
--
-- No retrocompatibility: nothing serves the cell gateway in any environment yet (the
-- gateway is off unless its address is set, and no chart sets it). Rows 000099 recorded
-- are carried over as the acknowledged applies say: a cell state takes the UID the apply
-- of its acknowledged key read back, and is dropped when no apply acknowledged that key
-- (a rebind of 000099 could rebind the pair after the apply, and the activation compares
-- with the apply's read-back, StatusVersion Ack). Rebinds are deleted, and every held
-- status is dropped: none was taken at a version, and the agent sends it again.

BEGIN;

-- The tables are locked in the order the delivery functions take them, commands before
-- cell states, so a reader in that order waits for the migration instead of deadlocking.
LOCK TABLE delivery_commands, delivery_cell_states IN ACCESS EXCLUSIVE MODE;
ALTER TABLE delivery_commands NO FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_cell_states NO FORCE ROW LEVEL SECURITY;
DELETE FROM delivery_commands WHERE kind = 'rebind';
UPDATE delivery_cell_states
SET status_uid = NULL, status_record_uid = NULL, status_epoch = NULL, status_revision = NULL,
    status_generation = NULL, status_observed_generation = NULL, status_ready = false,
    status_digest = NULL, status_received_at = NULL
WHERE status_uid IS NOT NULL;
DELETE FROM delivery_cell_states s
WHERE NOT EXISTS (SELECT 1 FROM delivery_commands c
                  WHERE c.environment_uid = s.environment_uid AND c.cell_id = s.cell_id
                    AND c.placement_epoch = s.acked_epoch AND c.revision = s.acked_revision
                    AND c.kind = 'apply' AND c.state = 'acknowledged');
UPDATE delivery_cell_states s
SET bound_uid = c.acked_resource_uid
FROM delivery_commands c
WHERE c.environment_uid = s.environment_uid AND c.cell_id = s.cell_id
  AND c.placement_epoch = s.acked_epoch AND c.revision = s.acked_revision
  AND c.kind = 'apply' AND c.state = 'acknowledged' AND s.bound_uid <> c.acked_resource_uid;
ALTER TABLE delivery_commands FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_cell_states FORCE ROW LEVEL SECURITY;

DROP FUNCTION delivery_report_status(TEXT, UUID, TEXT, TEXT, BIGINT, BIGINT, BIGINT, BIGINT, BIGINT, BOOLEAN, TEXT);
DROP FUNCTION delivery_acknowledge_command(TEXT, UUID, UUID, TEXT, TEXT, BIGINT, TEXT);
DROP TABLE delivery_retired_records;

-- Commands: apply and retire only, one per key.
DROP INDEX uq_delivery_commands_key;
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_rebind_target;
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_target_uids;
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_acked;
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_acked_record_uid_length;
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_kind_check;
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_apply_cell;
ALTER TABLE delivery_commands
    DROP COLUMN target_resource_uid, DROP COLUMN target_record_uid, DROP COLUMN acked_record_uid;
ALTER TABLE delivery_commands
    ADD CONSTRAINT delivery_commands_kind_check CHECK (kind IN ('apply', 'retire')),
    ADD CONSTRAINT delivery_commands_apply_cell CHECK (kind <> 'apply' OR cell_id = revision_cell_id),
    ADD CONSTRAINT delivery_commands_key UNIQUE (environment_uid, cell_id, placement_epoch, revision, kind),
    ADD CONSTRAINT delivery_commands_acked CHECK ((state = 'acknowledged') = (
        acked_resource_uid IS NOT NULL AND acked_generation IS NOT NULL
        AND acked_snapshot_digest IS NOT NULL));

-- The guard trigger of 000092 again, without the rebind's targets.
CREATE OR REPLACE FUNCTION delivery_commands_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.state <> 'pending' THEN
        RAISE EXCEPTION 'delivery command % is % and never changes again', OLD.id, OLD.state
            USING ERRCODE = 'check_violation';
    END IF;
    IF (NEW.id, NEW.tenant_id, NEW.environment_uid, NEW.cell_id, NEW.placement_epoch, NEW.revision,
        NEW.revision_cell_id, NEW.kind, NEW.snapshot_digest)
       IS DISTINCT FROM
       (OLD.id, OLD.tenant_id, OLD.environment_uid, OLD.cell_id, OLD.placement_epoch, OLD.revision,
        OLD.revision_cell_id, OLD.kind, OLD.snapshot_digest) THEN
        RAISE EXCEPTION 'delivery command % keeps its identity and key', OLD.id
            USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.attempts < OLD.attempts THEN
        RAISE EXCEPTION 'delivery command % attempts only grow (% to %)', OLD.id, OLD.attempts, NEW.attempts
            USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.state IN ('superseded', 'failed') THEN
        NEW.claim_id := NULL;
        NEW.claim_expires_at := NULL;
    END IF;
    RETURN NEW;
END
$$;

-- Cell states: the acknowledged key and UID, the version, and the status held.
ALTER TABLE delivery_cell_states DROP CONSTRAINT delivery_cell_states_status_from_bound_pair;
ALTER TABLE delivery_cell_states DROP CONSTRAINT delivery_cell_states_status_whole;
ALTER TABLE delivery_cell_states
    DROP COLUMN bound_record_uid, DROP COLUMN binding_generation, DROP COLUMN status_record_uid,
    DROP COLUMN accepted_seq, DROP COLUMN bound_at;
ALTER TABLE delivery_cell_states RENAME COLUMN bound_uid TO acked_resource_uid;
ALTER TABLE delivery_cell_states RENAME CONSTRAINT delivery_cell_states_bound_uid_check
    TO delivery_cell_states_acked_resource_uid_check;
ALTER TABLE delivery_cell_states RENAME CONSTRAINT delivery_cell_states_bound_uid_length
    TO delivery_cell_states_acked_resource_uid_length;
ALTER TABLE delivery_cell_states
    ADD COLUMN status_version BIGINT NOT NULL DEFAULT 1 CHECK (status_version >= 1),
    -- The version the held status was taken at, which the agent got before it read the
    -- release (StatusVersion st.base): the certification compares it with its request's.
    ADD COLUMN status_base_version BIGINT,
    ADD CONSTRAINT delivery_cell_states_status_base_version CHECK (
        status_base_version IS NULL OR (status_base_version >= 1 AND status_base_version < status_version)),
    -- A status held is of the acknowledged key (StatusVersion AcceptedOfAckedKey).
    ADD CONSTRAINT delivery_cell_states_status_of_acked_key CHECK (
        status_uid IS NULL OR (status_epoch = acked_epoch AND status_revision = acked_revision)),
    ADD CONSTRAINT delivery_cell_states_status_whole CHECK (
        (status_uid IS NULL) = (status_epoch IS NULL)
        AND (status_uid IS NULL) = (status_revision IS NULL)
        AND (status_uid IS NULL) = (status_generation IS NULL)
        AND (status_uid IS NULL) = (status_observed_generation IS NULL)
        AND (status_uid IS NULL) = (status_digest IS NULL)
        AND (status_uid IS NULL) = (status_received_at IS NULL)
        AND (status_uid IS NULL) = (status_base_version IS NULL)
        AND (status_uid IS NOT NULL OR NOT status_ready));

-- Records the agent's reply after it took a claimed apply, wrote it, and read back the
-- release (AckAttempt Accept; StatusVersion Ack). The command is locked first, then the
-- cell state. Outcomes:
--   acknowledged  the command is acknowledged: the cell state holds its key and the UID
--                 read back, its version moved, and the status it held is dropped
--   replayed      the same reply was already recorded under this claim
--   not_current   the claim is not the current, unexpired claim of a pending command of the
--                 cell (an expired one is dropped for good)
--   not_apply     a retirement is confirmed by its cleanup, not by an acknowledgement
--   diverged      the cell holds other manifests under the apply's key: the command is
--                 blocked and nothing delivers it again
--   uid_retired   the release UID was replaced by an earlier acknowledgement; a UID never
--                 comes back, so this refuses only a cell that lies
-- Only the command's current attempt acknowledges (AttemptGuarded), and only a command of
-- the agent's cell (CellGuarded: the cell comes from the certificate). Only one command of
-- the pair is pending, so the command's lock serializes the acknowledgements of the
-- environment in the cell. The rows it inserts take the environment's row FOR KEY SHARE
-- through their foreign keys, after the command, as in 000099.
CREATE FUNCTION delivery_acknowledge_command(p_cell_id TEXT, p_id UUID, p_claim_id UUID,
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

-- Judges one status of an environment's EnvironmentRelease in the cell (StatusVersion
-- Receive). The cell state is locked, so the decision and the version it moves are one
-- step against every acknowledgement and every other status. Outcomes:
--   accepted   the version is the one the cell state holds, the key is the acknowledged
--              one, the key's apply was acknowledged with the status's digest, and the
--              status differs from the one held: it is held, and the version moves
--   unchanged  all of that, but the status is the one held: nothing changes
--   stale      anything else: no cell state, another version (an acknowledgement or
--              another status came between the version the agent got and this call), or
--              another key or digest. The agent gets the version again and reads again.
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

-- The status versions of the cell's environments p_environment_uids, in their order
-- (StatusVersion GetVersion): 0 for an environment the cell never acknowledged, whose
-- statuses no call can accept yet.
CREATE FUNCTION delivery_status_versions(p_cell_id TEXT, p_environment_uids UUID[])
RETURNS BIGINT[]
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_status_versions');
    IF p_cell_id IS NULL OR p_environment_uids IS NULL OR array_position(p_environment_uids, NULL) IS NOT NULL THEN
        RAISE EXCEPTION 'delivery_status_versions takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF cardinality(p_environment_uids) > 1000 THEN
        RAISE EXCEPTION 'delivery_status_versions: % environments, above 1000', cardinality(p_environment_uids)
            USING ERRCODE = 'LD006';
    END IF;
    RETURN ARRAY(
        SELECT COALESCE(s.status_version, 0)
        FROM unnest(p_environment_uids) WITH ORDINALITY AS u(environment_uid, n)
        LEFT JOIN public.delivery_cell_states s
          ON s.cell_id = p_cell_id AND s.environment_uid = u.environment_uid
        ORDER BY u.n);
END
$$;

-- Privileges, as in 000099.
REVOKE ALL ON FUNCTION delivery_acknowledge_command(TEXT, UUID, UUID, TEXT, BIGINT, TEXT),
    delivery_report_status(TEXT, UUID, BIGINT, TEXT, BIGINT, BIGINT, BIGINT, BIGINT, BOOLEAN, TEXT),
    delivery_status_versions(TEXT, UUID[])
    FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delivery_acknowledge_command(TEXT, UUID, UUID, TEXT, BIGINT, TEXT),
    delivery_report_status(TEXT, UUID, BIGINT, TEXT, BIGINT, BIGINT, BIGINT, BIGINT, BOOLEAN, TEXT),
    delivery_status_versions(TEXT, UUID[])
    TO loop_runtime_worker;

COMMIT;
