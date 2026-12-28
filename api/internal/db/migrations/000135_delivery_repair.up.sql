-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The delivery repair sweep (slice 7 of #1094, plan section 4.5;
-- formal/delivery/RepairSweep.tla).
--
-- The outbox hands a cell its environment's newest command once and counts it delivered
-- from the cell's read-back. Two things undo a delivery after the acknowledgement, and
-- nothing in the outbox hands the revision out again:
--   - the cell reports the release missing (a restore of the cell, a namespace deleted
--     and made again): delivery_report_unobservable records RELEASE_MISSING, no more;
--   - the cell reports a status of a release with another UID than the one acknowledged
--     (the release deleted and created again): the decision refuses it, for good.
-- delivery_repair_environment issues the apply command of the environment's current key
-- again in both cases, and only that key: the same revision and epoch, never a new
-- revision, so it starts no operation and the cell's admission holds it to the same rule
-- as any other command. The agent then writes the release if it is missing, and its
-- acknowledgement takes the UID the cell holds (delivery_acknowledge_command retires the
-- old UID and clears its status), so the next status can certify the revision again.
--
-- A command's key was unique per kind; a redelivery is a second command of the same key,
-- told apart by its redelivery number (0 for the command the revision issued). The
-- one-pending index still holds one pending command per environment and cell.
--
-- The sweep redelivers only once the revision's operation succeeded (or the revision has
-- none) and no operation is in flight: an operation in flight is the deadlines' to end,
-- and a failure that ended it while a redelivered command still waited would let the
-- failed content run. What it cannot repair it names:
--   - needs_new_revision: the agent failed or blocked the current key's command. Every
--     refusal of the agent is final for its key (a digest it cannot match, an epoch the
--     cell does not authorize, a tombstone, a newer key in the cell). So is a command of
--     the current key a restore superseded before the cell had it;
--   - needs_compensation: the cell lost or replaced the release of a revision whose
--     operation ended failed or cancelled. Its content must not run again; bringing the
--     cell back is the compensation's (plan section 4.7, #1464). So is a cell that holds
--     a release UID the API retired: its acknowledgement would be refused, and the
--     redelivered command would stay pending for good.
-- The worker counts and logs them for an alert.
--
-- A report of a missing release triggers one redelivery at most: the call records the
-- report it consumed (repaired_unobservable_session, repaired_unobservable_seq). A report
-- read before the redelivery landed but taken after it triggers one more, which finds the
-- release and only acknowledges it again: bounded, never a loop. A status of another UID
-- needs no marker, since the acknowledgement of the redelivery clears it.

BEGIN;

ALTER TABLE delivery_commands ADD COLUMN redelivery INTEGER NOT NULL DEFAULT 0 CHECK (redelivery >= 0);
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_key;
ALTER TABLE delivery_commands
    ADD CONSTRAINT delivery_commands_key UNIQUE (environment_uid, cell_id, placement_epoch, revision, kind, redelivery);

-- The guard of 000103 with the redelivery number in a command's identity.
CREATE OR REPLACE FUNCTION delivery_commands_guard() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF OLD.state <> 'pending' THEN
        RAISE EXCEPTION 'delivery command % is % and never changes again', OLD.id, OLD.state
            USING ERRCODE = 'check_violation';
    END IF;
    IF (NEW.id, NEW.tenant_id, NEW.environment_uid, NEW.cell_id, NEW.placement_epoch, NEW.revision,
        NEW.revision_cell_id, NEW.kind, NEW.snapshot_digest, NEW.redelivery)
       IS DISTINCT FROM
       (OLD.id, OLD.tenant_id, OLD.environment_uid, OLD.cell_id, OLD.placement_epoch, OLD.revision,
        OLD.revision_cell_id, OLD.kind, OLD.snapshot_digest, OLD.redelivery) THEN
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

ALTER TABLE delivery_cell_states
    ADD COLUMN repaired_unobservable_session BIGINT,
    ADD COLUMN repaired_unobservable_seq BIGINT,
    ADD CONSTRAINT delivery_cell_states_repaired_whole
        CHECK ((repaired_unobservable_session IS NULL) = (repaired_unobservable_seq IS NULL));

-- The environments a pass of the sweep looks at, in UUID order after p_after, at most
-- p_limit: serving, not deleted, no command pending in their cell, and a trigger in their
-- cell's state or a command given up at their current key (also before the cell ever
-- acknowledged one, when it has no state yet). The call on each decides under the lock;
-- this list only keeps the pass short.
CREATE FUNCTION delivery_repair_candidates(p_after UUID, p_limit INTEGER)
RETURNS SETOF UUID
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT e.environment_uid
    FROM public.delivery_environments e
    LEFT JOIN public.delivery_cell_states s ON s.environment_uid = e.environment_uid AND s.cell_id = e.cell_id
    WHERE e.environment_uid > p_after AND e.deleted_at IS NULL AND e.recovery_mode = 'serving'
      AND NOT EXISTS (SELECT 1 FROM public.delivery_commands c
                      WHERE c.environment_uid = e.environment_uid AND c.cell_id = e.cell_id
                        AND c.state = 'pending')
      AND ((s.unobservable_reason = 'RELEASE_MISSING'
            AND (s.repaired_unobservable_session IS NULL
                 OR (s.unobservable_session, s.unobservable_seq)
                    > (s.repaired_unobservable_session, s.repaired_unobservable_seq)))
           OR (s.status_uid IS NOT NULL AND s.status_uid <> s.acked_resource_uid)
           OR EXISTS (SELECT 1 FROM public.delivery_commands c
                      WHERE c.environment_uid = e.environment_uid AND c.cell_id = e.cell_id
                        AND c.kind = 'apply' AND c.placement_epoch = e.placement_epoch
                        AND c.revision = e.last_revision AND c.state IN ('failed', 'blocked')))
    ORDER BY e.environment_uid
    LIMIT p_limit
$$;

-- Repair one environment, in a transaction of its own under READ COMMITTED, with the
-- environment's row locked first, as every operation and delivery_append_revision lock it,
-- then its cell's state. It answers:
--   redelivered, with reason RELEASE_MISSING or UID_DIVERGED: the apply command of the
--     current key is pending again;
--   needs_new_revision, with reason COMMAND_FAILED, COMMAND_BLOCKED or
--     COMMAND_SUPERSEDED (a restore superseded it before the cell had it);
--   needs_compensation, with reason OPERATION_FAILED, OPERATION_CANCELLED or
--     UID_RETIRED;
--   nothing: no repair is due, or not yet (an operation in flight), or anything changed
--     since the list was read.
-- With the key (placement_epoch, revision) it looked at, or NULLs for nothing.
CREATE FUNCTION delivery_repair_environment(p_environment_uid UUID)
RETURNS TABLE (outcome TEXT, reason TEXT, placement_epoch BIGINT, revision BIGINT)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    env public.delivery_environments;
    st  public.delivery_cell_states;
    obs public.delivery_cell_observations;
    cmd public.delivery_commands;
    op_state TEXT;
    trigger_ TEXT;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_repair_environment');
    IF p_environment_uid IS NULL THEN
        RAISE EXCEPTION 'delivery_repair_environment takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION 'a delivery repair runs under READ COMMITTED, not %: an older snapshot misses the revision a deploy just recorded',
            current_setting('transaction_isolation') USING ERRCODE = 'LD035';
    END IF;
    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF NOT FOUND OR env.deleted_at IS NOT NULL OR env.recovery_mode <> 'serving' OR env.last_revision < 1 THEN
        RETURN QUERY SELECT 'nothing'::text, ''::text, NULL::bigint, NULL::bigint;
        RETURN;
    END IF;
    -- Redundant with the newest command below being acknowledged, and with the one-pending
    -- index: a pending command of the cell is the outbox's to deliver.
    IF EXISTS (SELECT 1 FROM public.delivery_commands c
               WHERE c.environment_uid = env.environment_uid AND c.cell_id = env.cell_id
                 AND c.state = 'pending') THEN
        RETURN QUERY SELECT 'nothing'::text, ''::text, NULL::bigint, NULL::bigint;
        RETURN;
    END IF;

    -- The newest command of the current key in the environment's cell. Given up, it
    -- needs a new revision, whatever the cell reports.
    SELECT * INTO cmd FROM public.delivery_commands c
    WHERE c.environment_uid = env.environment_uid AND c.cell_id = env.cell_id AND c.kind = 'apply'
      AND c.placement_epoch = env.placement_epoch AND c.revision = env.last_revision
    ORDER BY c.redelivery DESC
    LIMIT 1;
    IF cmd.state IN ('failed', 'blocked') THEN
        RETURN QUERY SELECT 'needs_new_revision'::text, 'COMMAND_' || upper(cmd.state),
            env.placement_epoch, env.last_revision;
        RETURN;
    END IF;

    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = env.environment_uid AND s.cell_id = env.cell_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RETURN QUERY SELECT 'nothing'::text, ''::text, NULL::bigint, NULL::bigint;
        RETURN;
    END IF;
    IF st.unobservable_reason = 'RELEASE_MISSING'
       AND (st.repaired_unobservable_session IS NULL
            OR (st.unobservable_session, st.unobservable_seq)
               > (st.repaired_unobservable_session, st.repaired_unobservable_seq)) THEN
        -- A report of an earlier observation session than the cell's current one says
        -- nothing about the release now.
        SELECT * INTO obs FROM public.delivery_cell_observations o WHERE o.cell_id = env.cell_id;
        IF FOUND AND obs.observation_session = st.unobservable_session THEN
            trigger_ := 'RELEASE_MISSING';
        END IF;
    END IF;
    IF trigger_ IS NULL AND st.status_uid IS NOT NULL AND st.status_uid <> st.acked_resource_uid THEN
        trigger_ := 'UID_DIVERGED';
        -- A UID the API retired came back (a restore of the cell): the agent would write
        -- nothing, as the key is the same, and delivery_acknowledge_command refuses it.
        IF EXISTS (SELECT 1 FROM public.delivery_retired_uids r
                   WHERE r.environment_uid = env.environment_uid AND r.cell_id = env.cell_id
                     AND r.resource_uid = st.status_uid) THEN
            RETURN QUERY SELECT 'needs_compensation'::text, 'UID_RETIRED'::text,
                env.placement_epoch, env.last_revision;
            RETURN;
        END IF;
    END IF;
    IF trigger_ IS NULL THEN
        RETURN QUERY SELECT 'nothing'::text, ''::text, NULL::bigint, NULL::bigint;
        RETURN;
    END IF;

    -- A revision recorded without an operation (000106) has no outcome to respect. A
    -- superseded operation never holds a revision (delivery_operations_pending).
    SELECT o.state INTO op_state FROM public.delivery_operations o
    WHERE o.environment_uid = env.environment_uid AND o.revision = env.last_revision;
    IF op_state IN ('failed', 'cancelled') THEN
        RETURN QUERY SELECT 'needs_compensation'::text, 'OPERATION_' || upper(op_state),
            env.placement_epoch, env.last_revision;
        RETURN;
    END IF;
    -- An operation in flight is the deadlines' to end.
    IF env.inflight_operation_id IS NOT NULL THEN
        RETURN QUERY SELECT 'nothing'::text, ''::text, NULL::bigint, NULL::bigint;
        RETURN;
    END IF;
    -- A restore supersedes the pending commands (000104) and issues none: a command of
    -- the current key it superseded was never delivered, and the sweep redelivers only an
    -- acknowledged one.
    IF cmd.state = 'superseded' THEN
        RETURN QUERY SELECT 'needs_new_revision'::text, 'COMMAND_SUPERSEDED'::text,
            env.placement_epoch, env.last_revision;
        RETURN;
    END IF;
    -- Only the acknowledged current key: an older acknowledgement is the outbox's to
    -- deliver past. Once the operation succeeded the two checks agree (the newest command
    -- of the key is acknowledged exactly when the cell acknowledged the key); each covers
    -- the other, as the pending check does above.
    IF cmd.state IS DISTINCT FROM 'acknowledged'
       OR st.acked_epoch <> env.placement_epoch OR st.acked_revision <> env.last_revision THEN
        RETURN QUERY SELECT 'nothing'::text, ''::text, NULL::bigint, NULL::bigint;
        RETURN;
    END IF;

    INSERT INTO public.delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
        revision_cell_id, kind, snapshot_digest, next_attempt_at, redelivery)
    VALUES (cmd.tenant_id, cmd.environment_uid, cmd.cell_id, cmd.placement_epoch, cmd.revision,
        cmd.revision_cell_id, 'apply', cmd.snapshot_digest, clock_timestamp(), cmd.redelivery + 1);
    IF trigger_ = 'RELEASE_MISSING' THEN
        UPDATE public.delivery_cell_states s
        SET repaired_unobservable_session = st.unobservable_session,
            repaired_unobservable_seq = st.unobservable_seq, updated_at = clock_timestamp()
        WHERE s.environment_uid = env.environment_uid AND s.cell_id = env.cell_id;
    END IF;
    RETURN QUERY SELECT 'redelivered'::text, trigger_, env.placement_epoch, env.last_revision;
END
$$;

REVOKE ALL ON FUNCTION delivery_repair_candidates(UUID, INTEGER), delivery_repair_environment(UUID) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delivery_repair_candidates(UUID, INTEGER), delivery_repair_environment(UUID)
    TO loop_runtime_worker;

COMMIT;
