-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The API as the only authority of the status binding (#1094, phase 5 of #1062;
-- formal/delivery/StatusBinding.tla).
--
-- The cell counts an environment's statuses in a durable record outside the
-- EnvironmentRelease (the EnvironmentStatusRecord). Both can be deleted and created again,
-- and each creation gets a UID that never comes back. The API binds a pair (resource UID,
-- record UID) only through the acknowledgement of a command: an apply, or a rebind. A
-- status is accepted only from the bound pair, with a sequence above the last one accepted
-- under the bound record. A status of a pair that is not bound, where neither UID is
-- retired, is refused, and the API issues a rebind of that pair in the same statement,
-- unless a command of the environment in the cell is pending: a pending apply keeps its
-- intent, and its acknowledgement binds too. The agent claims a rebind like an apply, reads
-- back the release and the record after the claim, and acknowledges what it read. A rebind
-- writes no release; the agent creates the record when there is none, as it does for an
-- apply (StatusEmission's CreateRecord).
--
-- What changes from 000093:
--   - an acknowledgement carries the record UID it read back, and binds the pair it read;
--     no reply names a UID as gone any more (acked_replaces_uid is dropped). What the new
--     binding replaces is retired for good, and so is whatever of a rebind's pair the agent
--     did not find live: its read came after the status that named it, and a UID never
--     comes back;
--   - a new record starts the accepted sequence again, and a new pair forgets the status
--     accepted from the old one;
--   - every binding adds one to the binding generation; accepted statuses are ordered by
--     (binding generation, sequence);
--   - a status is judged on its pair first, then on its sequence, then on its key, and a
--     status of an acknowledged key is accepted from the bound pair whichever UID the
--     acknowledgement recorded, since the release may have been created again and rebound.
--
-- Threat model and trust boundary, as in 000092 and 000093. A cell that lies can only
-- misreport its own environments, never revive a retired UID, and never bind a pair of
-- another cell: the gateway takes the cell from the certificate, and every function here
-- is scoped to that cell.
--
-- Nothing serves the cell gateway's replies before this migration in any environment (the
-- gateway is off unless its address is set, and no chart sets it), so delivery_cell_states
-- holds no row and no command is acknowledged. A database that holds either (one where
-- this migration was rolled back after cells replied) has bindings with no record, which
-- this migration cannot invent: it refuses to run, and says so, before it changes anything.

BEGIN;

ALTER TABLE delivery_cell_states NO FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_commands NO FORCE ROW LEVEL SECURITY;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM delivery_cell_states)
       OR EXISTS (SELECT 1 FROM delivery_commands WHERE state = 'acknowledged') THEN
        RAISE EXCEPTION '000098 binds the record each acknowledgement read back, and this database holds bindings recorded without one: empty delivery_cell_states and the acknowledged delivery_commands first'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
END
$$;
ALTER TABLE delivery_commands FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_cell_states FORCE ROW LEVEL SECURITY;

-- A rebind is a command of the environment's cell, for the key it last acknowledged,
-- naming the pair a refused status came from.
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_kind_check;
ALTER TABLE delivery_commands ADD CONSTRAINT delivery_commands_kind_check
    CHECK (kind IN ('apply', 'retire', 'rebind'));
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_apply_cell;
ALTER TABLE delivery_commands ADD CONSTRAINT delivery_commands_apply_cell
    CHECK (kind NOT IN ('apply', 'rebind') OR cell_id = revision_cell_id);
ALTER TABLE delivery_commands
    ADD COLUMN target_resource_uid TEXT,
    ADD COLUMN target_record_uid   TEXT,
    ADD CONSTRAINT delivery_commands_rebind_target CHECK (
        (kind = 'rebind') = (target_resource_uid IS NOT NULL AND target_record_uid IS NOT NULL)
        AND (target_resource_uid IS NULL) = (target_record_uid IS NULL)),
    ADD CONSTRAINT delivery_commands_target_uids CHECK (
        target_resource_uid <> '' AND octet_length(target_resource_uid) <= 128
        AND target_record_uid <> '' AND octet_length(target_record_uid) <= 128);
-- One apply and one retirement per key, as before; a key may need several rebinds (two
-- records lost in one revision), one after the other: only one command of the pair is
-- ever pending (uq_delivery_commands_pending).
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_key;
CREATE UNIQUE INDEX uq_delivery_commands_key
    ON delivery_commands (environment_uid, cell_id, placement_epoch, revision, kind)
    WHERE kind <> 'rebind';

-- The acknowledgement records the pair it read back and the digest of the release, which
-- for a rebind need not be the command's: a reply sent again is recognised by all of them.
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_acked;
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_acked_replaces_uid_length;
ALTER TABLE delivery_commands DROP COLUMN acked_replaces_uid;
ALTER TABLE delivery_commands
    ADD COLUMN acked_record_uid TEXT,
    ADD COLUMN acked_snapshot_digest TEXT CHECK (acked_snapshot_digest ~ '^[0-9a-f]{64}$'),
    ADD CONSTRAINT delivery_commands_acked CHECK ((state = 'acknowledged') = (
        acked_resource_uid IS NOT NULL AND acked_record_uid IS NOT NULL AND acked_generation IS NOT NULL
        AND acked_snapshot_digest IS NOT NULL)),
    ADD CONSTRAINT delivery_commands_acked_record_uid_length CHECK (octet_length(acked_record_uid) <= 128);

-- The guard trigger of 000092, with the rebind's target in the identity a command keeps.
CREATE OR REPLACE FUNCTION delivery_commands_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.state <> 'pending' THEN
        RAISE EXCEPTION 'delivery command % is % and never changes again', OLD.id, OLD.state
            USING ERRCODE = 'check_violation';
    END IF;
    IF (NEW.id, NEW.tenant_id, NEW.environment_uid, NEW.cell_id, NEW.placement_epoch, NEW.revision,
        NEW.revision_cell_id, NEW.kind, NEW.snapshot_digest, NEW.target_resource_uid, NEW.target_record_uid)
       IS DISTINCT FROM
       (OLD.id, OLD.tenant_id, OLD.environment_uid, OLD.cell_id, OLD.placement_epoch, OLD.revision,
        OLD.revision_cell_id, OLD.kind, OLD.snapshot_digest, OLD.target_resource_uid, OLD.target_record_uid) THEN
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

-- The bound pair, its generation, and the record of the last accepted status.
ALTER TABLE delivery_cell_states
    ADD COLUMN bound_record_uid   TEXT   NOT NULL CHECK (bound_record_uid <> '' AND octet_length(bound_record_uid) <= 128),
    ADD COLUMN binding_generation BIGINT NOT NULL CHECK (binding_generation >= 1),
    ADD COLUMN status_record_uid  TEXT;
ALTER TABLE delivery_cell_states DROP CONSTRAINT delivery_cell_states_status_from_bound;
ALTER TABLE delivery_cell_states DROP CONSTRAINT delivery_cell_states_status_whole;
ALTER TABLE delivery_cell_states
-- What was accepted last came from the bound pair (StatusBinding AcceptedFromBoundPair).
    ADD CONSTRAINT delivery_cell_states_status_from_bound_pair
        CHECK (status_uid IS NULL OR (status_uid = bound_uid AND status_record_uid = bound_record_uid)),
    ADD CONSTRAINT delivery_cell_states_status_whole CHECK (
        (status_uid IS NULL) = (status_record_uid IS NULL)
        AND (status_uid IS NULL) = (status_epoch IS NULL)
        AND (status_uid IS NULL) = (status_revision IS NULL)
        AND (status_uid IS NULL) = (status_received_at IS NULL)
        AND (status_uid IS NOT NULL OR NOT status_ready));

-- Records that were bound and replaced, or that a rebind did not find live: never bound
-- again.
CREATE TABLE delivery_retired_records (
    environment_uid UUID        NOT NULL,
    cell_id         TEXT        NOT NULL REFERENCES cells(cell_id) ON DELETE RESTRICT,
    tenant_id       TEXT        NOT NULL,
    record_uid      TEXT        NOT NULL CHECK (record_uid <> '' AND octet_length(record_uid) <= 128),
    retired_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (environment_uid, cell_id, record_uid),
    CONSTRAINT delivery_retired_records_environment
        FOREIGN KEY (environment_uid, tenant_id)
        REFERENCES delivery_environments (environment_uid, tenant_id) ON DELETE RESTRICT
);
ALTER TABLE delivery_retired_records ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_retired_records FORCE ROW LEVEL SECURITY;
CREATE POLICY delivery_retired_records_tenant_isolation ON delivery_retired_records
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY delivery_retired_records_worker_functions ON delivery_retired_records TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');

DROP FUNCTION delivery_acknowledge_command(TEXT, UUID, UUID, TEXT, BIGINT, TEXT, TEXT);
DROP FUNCTION delivery_report_status(TEXT, UUID, TEXT, BIGINT, BIGINT, BIGINT, BIGINT, BIGINT, BOOLEAN, TEXT);

-- Records the agent's reply after it took a claimed command, wrote it when it is an apply,
-- and read back the release and the record (AckAttempt Accept; StatusBinding Ack). The
-- command is locked first, then the cell state. Outcomes:
--   acknowledged  the command is acknowledged and the pair it read back bound
--   replayed      the same reply was already recorded under this claim
--   not_current   the claim is not the current, unexpired claim of a pending command of the
--                 cell (an expired one is dropped for good)
--   not_apply     a retirement is confirmed by its cleanup, not by an acknowledgement
--   diverged      the cell holds other manifests under an apply's key: the command is
--                 blocked and nothing delivers it again
--   uid_retired   the resource or the record was retired earlier and is never bound again
-- Only the command's current attempt binds (AttemptGuarded), and only a command of the
-- agent's cell (CellGuarded: the cell comes from the certificate). The command's lock
-- serializes every binding of the environment in the cell: only one command of the pair is
-- pending, so the binding generation the acknowledgement sets is the one the command was
-- issued for. The rows it inserts take the environment's row FOR KEY SHARE through their
-- foreign keys, after the command; no function of the outbox holds that row in a mode
-- that conflicts (delivery_record_revision takes it FOR NO KEY UPDATE, below), so holding
-- a command never makes anything wait for the environment's row.
CREATE FUNCTION delivery_acknowledge_command(p_cell_id TEXT, p_id UUID, p_claim_id UUID,
    p_resource_uid TEXT, p_record_uid TEXT, p_generation BIGINT, p_snapshot_digest TEXT)
RETURNS TEXT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    cmd public.delivery_commands;
    st  public.delivery_cell_states;
BEGIN
    IF num_nulls(p_cell_id, p_id, p_claim_id, p_resource_uid, p_record_uid, p_generation, p_snapshot_digest) > 0 THEN
        RAISE EXCEPTION 'delivery_acknowledge_command takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_resource_uid = '' OR p_record_uid = '' OR octet_length(p_resource_uid) > 128
       OR octet_length(p_record_uid) > 128 OR p_generation < 1 OR p_snapshot_digest !~ '^[0-9a-f]{64}$' THEN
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
        IF COALESCE(cmd.acked_resource_uid = p_resource_uid AND cmd.acked_record_uid = p_record_uid
                    AND cmd.acked_generation = p_generation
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
    IF cmd.kind NOT IN ('apply', 'rebind') THEN
        RETURN 'not_apply';
    END IF;
    -- An apply's read-back must hold the command's manifests. A rebind binds identities
    -- only: the release may hold a newer revision whose apply failed, and what a status
    -- reports of it is judged against that revision's command when the status arrives.
    IF cmd.kind = 'apply' AND p_snapshot_digest IS DISTINCT FROM cmd.snapshot_digest THEN
        UPDATE public.delivery_commands c
        SET state = 'blocked', completed_at = clock_timestamp(), updated_at = clock_timestamp(),
            last_error = format('the cell holds digest %s under revision %s, not %s',
                p_snapshot_digest, cmd.revision, cmd.snapshot_digest)
        WHERE c.id = p_id;
        RETURN 'diverged';
    END IF;
    -- A second line: what the agent read after its claim is live, and nothing live is
    -- retired (StatusBinding LiveNeverRetired), so this refuses only a cell that lies.
    IF EXISTS (SELECT 1 FROM public.delivery_retired_uids r
               WHERE r.environment_uid = cmd.environment_uid AND r.cell_id = cmd.cell_id
                 AND r.resource_uid = p_resource_uid)
       OR EXISTS (SELECT 1 FROM public.delivery_retired_records r
                  WHERE r.environment_uid = cmd.environment_uid AND r.cell_id = cmd.cell_id
                    AND r.record_uid = p_record_uid) THEN
        RETURN 'uid_retired';
    END IF;

    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = cmd.environment_uid AND s.cell_id = cmd.cell_id
    FOR UPDATE;
    IF NOT FOUND THEN
        INSERT INTO public.delivery_cell_states (environment_uid, cell_id, tenant_id, bound_uid,
            bound_record_uid, binding_generation, acked_epoch, acked_revision, bound_at, updated_at)
        VALUES (cmd.environment_uid, cmd.cell_id, cmd.tenant_id, p_resource_uid, p_record_uid, 1,
            cmd.placement_epoch, cmd.revision, clock_timestamp(), clock_timestamp());
    ELSE
        -- What the new binding replaces, and what of a rebind's pair the agent did not find
        -- live, is retired for good.
        INSERT INTO public.delivery_retired_uids (environment_uid, cell_id, tenant_id, resource_uid)
        SELECT cmd.environment_uid, cmd.cell_id, cmd.tenant_id, u
        FROM (VALUES (st.bound_uid), (cmd.target_resource_uid)) v(u)
        WHERE u IS NOT NULL AND u <> p_resource_uid
        ON CONFLICT DO NOTHING;
        INSERT INTO public.delivery_retired_records (environment_uid, cell_id, tenant_id, record_uid)
        SELECT cmd.environment_uid, cmd.cell_id, cmd.tenant_id, k
        FROM (VALUES (st.bound_record_uid), (cmd.target_record_uid)) v(k)
        WHERE k IS NOT NULL AND k <> p_record_uid
        ON CONFLICT DO NOTHING;
        -- A new pair forgets what was accepted of the old one (CheckInvalidate), before the
        -- binding moves: the status always names the bound pair.
        IF (st.bound_uid, st.bound_record_uid) IS DISTINCT FROM (p_resource_uid, p_record_uid) THEN
            UPDATE public.delivery_cell_states s
            SET status_uid = NULL, status_record_uid = NULL, status_epoch = NULL, status_revision = NULL,
                status_generation = NULL, status_observed_generation = NULL, status_ready = false,
                status_digest = NULL, status_received_at = NULL
            WHERE s.environment_uid = cmd.environment_uid AND s.cell_id = cmd.cell_id;
        END IF;
        -- A new record counts from 1 again.
        UPDATE public.delivery_cell_states s
        SET bound_uid = p_resource_uid, bound_record_uid = p_record_uid,
            binding_generation = s.binding_generation + 1,
            accepted_seq = CASE WHEN s.bound_record_uid = p_record_uid THEN s.accepted_seq ELSE 0 END,
            bound_at = CASE WHEN (s.bound_uid, s.bound_record_uid) = (p_resource_uid, p_record_uid)
                            THEN s.bound_at ELSE clock_timestamp() END,
            updated_at = clock_timestamp()
        WHERE s.environment_uid = cmd.environment_uid AND s.cell_id = cmd.cell_id;
    END IF;

    -- The acknowledged key only grows: only the newest command of the pair is pending, and a
    -- rebind carries the key last acknowledged.
    UPDATE public.delivery_cell_states s
    SET acked_epoch = cmd.placement_epoch, acked_revision = cmd.revision, updated_at = clock_timestamp()
    WHERE s.environment_uid = cmd.environment_uid AND s.cell_id = cmd.cell_id;
    -- The claim stays on the acknowledged command, so the same reply sent again is recognised.
    UPDATE public.delivery_commands c
    SET state = 'acknowledged', acked_resource_uid = p_resource_uid, acked_record_uid = p_record_uid,
        acked_generation = p_generation, acked_snapshot_digest = p_snapshot_digest, completed_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE c.id = p_id;
    RETURN 'acknowledged';
END
$$;

-- delivery_record_revision of 000092, with the environment's row locked FOR NO KEY UPDATE
-- instead of FOR UPDATE. It still excludes every other revision and settlement of the
-- environment (both take the row FOR NO KEY UPDATE) and every status (FOR SHARE, which
-- waits for it), and it no longer conflicts with the FOR KEY SHARE that the foreign keys of
-- an acknowledgement's rows take. A revision waits for the pending command it supersedes;
-- an acknowledgement that holds that command, in its own transaction or in the claim's,
-- would otherwise wait for the revision's row lock in turn, and one of the two would be
-- aborted as a deadlock. The function keeps its owner and grants.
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

-- Judges one status of an environment's EnvironmentRelease in the cell (StatusBinding
-- Receive and RequestRebind). The environment's row is locked first, shared: a new revision
-- (delivery_record_revision locks the row FOR NO KEY UPDATE) waits for this call and this
-- call for it, so a rebind is never issued next to an apply recorded at the same time. Then the
-- status's key's apply command and the cell state, in the order the acknowledgement locks
-- them, so the decision sees every acknowledgement whole or not at all. Outcomes:
--   accepted       the pair is bound, the sequence is above the last one accepted, the
--                  epoch is the acknowledged one, and the key's apply command is
--                  acknowledged with the status's digest
--   ahead          the pair is bound, the sequence is above the last one accepted, and the
--                  key's apply command is still pending with the status's digest: its
--                  acknowledgement can still come, and the agent reports it again after it
--   rebind_issued  the pair is not bound and neither UID is retired, a pair is bound, and
--                  no command of the environment in the cell is pending: a rebind of the
--                  status's pair is issued, in this statement
--   not_bound      the pair is not bound and nothing is issued: no pair is bound yet, or a
--                  command is pending, whose acknowledgement binds
--   stale          anything else, which no later call can accept: a retired UID, a sequence
--                  at or below the last one accepted, a key that is not the cell's
CREATE FUNCTION delivery_report_status(p_cell_id TEXT, p_environment_uid UUID, p_resource_uid TEXT,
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

-- Privileges, as in 000093.
REVOKE ALL ON delivery_retired_records FROM PUBLIC;
REVOKE ALL ON FUNCTION delivery_acknowledge_command(TEXT, UUID, UUID, TEXT, TEXT, BIGINT, TEXT),
    delivery_report_status(TEXT, UUID, TEXT, TEXT, BIGINT, BIGINT, BIGINT, BIGINT, BIGINT, BOOLEAN, TEXT)
    FROM PUBLIC;
REVOKE ALL ON delivery_retired_records FROM loop_runtime_worker;
GRANT SELECT ON delivery_retired_records TO loop_runtime_worker;
GRANT EXECUTE ON FUNCTION delivery_acknowledge_command(TEXT, UUID, UUID, TEXT, TEXT, BIGINT, TEXT),
    delivery_report_status(TEXT, UUID, TEXT, TEXT, BIGINT, BIGINT, BIGINT, BIGINT, BIGINT, BOOLEAN, TEXT)
    TO loop_runtime_worker;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'REVOKE ALL ON delivery_retired_records FROM loop_console';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'REVOKE ALL ON delivery_retired_records FROM loop_runtime_api';
        EXECUTE 'GRANT SELECT ON delivery_retired_records TO loop_runtime_api';
    END IF;
END
$$;

COMMIT;
