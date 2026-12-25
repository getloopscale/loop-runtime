-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Verified acknowledgements and statuses with a durable sequence (#1094, phase 5 of #1062;
-- formal/delivery/AckAttempt.tla and StatusBinding.tla).
--
-- A command is acknowledged only under its current, unexpired claim, with the snapshot
-- digest, the resource UID and the generation the agent read back from the cell. A
-- read-back digest that differs from the command's blocks the command: nothing delivers it
-- again. The acknowledgement keeps its claim, so the same reply sent again after a lost
-- response is recognised.
--
-- delivery_cell_states holds, per environment and cell, the UID of the EnvironmentRelease
-- bound by the first acknowledgement, the newest key acknowledged, and the last status
-- accepted. A status is accepted only from the bound UID, for the acknowledged epoch, for a
-- key already acknowledged, and with a sequence above the last one accepted. The cell
-- reserves that sequence in a durable record outside the resource, so a recreated resource
-- continues above it. A new UID is bound only by an acknowledgement under a current claim
-- that shows the bound one gone; the old UID is retired for good, the status taken from it
-- is forgotten, and the accepted sequence stays.
--
-- Threat model, as in 000092: the schema's owner is trusted, and the serving roles reach
-- these tables only through the functions granted to them.
--
-- Trust boundary: what the cell observes of its own cluster (the UID and generation it read
-- back, that the bound resource is gone, the sequence it reserved) reaches the API only as
-- the authenticated cell's report, relayed by the worker role under the cell's current
-- claim. The API cannot observe the cell's cluster, so it checks every report against what
-- it recorded (the command's digest and key, the bound UID, the retired UIDs, the accepted
-- sequence) and binds it to the cell it came from; a cell that lies can only misreport its
-- own environments' bookkeeping, never another cell's, and never revive a retired UID.

BEGIN;

ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_state_check;
ALTER TABLE delivery_commands ADD CONSTRAINT delivery_commands_state_check
    CHECK (state IN ('pending', 'acknowledged', 'superseded', 'failed', 'blocked'));
ALTER TABLE delivery_commands
    ADD COLUMN acked_resource_uid TEXT,
    ADD COLUMN acked_generation   BIGINT,
    ADD COLUMN acked_replaces_uid TEXT,
    ADD CONSTRAINT delivery_commands_acked
        CHECK ((state = 'acknowledged') = (acked_resource_uid IS NOT NULL AND acked_generation IS NOT NULL)),
    ADD CONSTRAINT delivery_commands_acked_by_claim
        CHECK (state <> 'acknowledged' OR claim_id IS NOT NULL);

CREATE TABLE delivery_cell_states (
    environment_uid            UUID        NOT NULL,
    cell_id                    TEXT        NOT NULL REFERENCES cells(cell_id) ON DELETE RESTRICT,
    tenant_id                  TEXT        NOT NULL,
    bound_uid                  TEXT        NOT NULL CHECK (bound_uid <> ''),
    acked_epoch                BIGINT      NOT NULL CHECK (acked_epoch >= 1),
    acked_revision             BIGINT      NOT NULL CHECK (acked_revision >= 1),
    accepted_seq               BIGINT      NOT NULL DEFAULT 0 CHECK (accepted_seq >= 0),
-- The last accepted status. status_uid is NULL until a status is accepted, and again
-- after a rebinding.
    status_uid                 TEXT,
    status_epoch               BIGINT,
    status_revision            BIGINT,
    status_generation          BIGINT,
    status_observed_generation BIGINT,
    status_ready               BOOLEAN     NOT NULL DEFAULT false,
    status_digest              TEXT,
    status_received_at         TIMESTAMPTZ,
    bound_at                   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at                 TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (environment_uid, cell_id),
    CONSTRAINT delivery_cell_states_environment
        FOREIGN KEY (environment_uid, tenant_id)
        REFERENCES delivery_environments (environment_uid, tenant_id) ON DELETE RESTRICT,
-- What was accepted last came from the bound UID (StatusBinding AcceptedFromBound).
    CONSTRAINT delivery_cell_states_status_from_bound CHECK (status_uid IS NULL OR status_uid = bound_uid),
    CONSTRAINT delivery_cell_states_status_whole CHECK (
        (status_uid IS NULL) = (status_epoch IS NULL)
        AND (status_uid IS NULL) = (status_revision IS NULL)
        AND (status_uid IS NULL) = (status_received_at IS NULL)
        AND (status_uid IS NOT NULL OR NOT status_ready))
);

CREATE TABLE delivery_retired_uids (
    environment_uid UUID        NOT NULL,
    cell_id         TEXT        NOT NULL REFERENCES cells(cell_id) ON DELETE RESTRICT,
    tenant_id       TEXT        NOT NULL,
    resource_uid    TEXT        NOT NULL CHECK (resource_uid <> ''),
    retired_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (environment_uid, cell_id, resource_uid),
    CONSTRAINT delivery_retired_uids_environment
        FOREIGN KEY (environment_uid, tenant_id)
        REFERENCES delivery_environments (environment_uid, tenant_id) ON DELETE RESTRICT
);

ALTER TABLE delivery_cell_states ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_cell_states FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_retired_uids ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_retired_uids FORCE ROW LEVEL SECURITY;

CREATE POLICY delivery_cell_states_tenant_isolation ON delivery_cell_states
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY delivery_retired_uids_tenant_isolation ON delivery_retired_uids
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- The transitions, as in 000092: functions that run as the schema's owner, which the worker
-- role calls; it writes none of these tables directly. Each returns its outcome rather than
-- raising it, so what the outcome writes (a blocked command, a dropped claim) commits with
-- the statement.
CREATE POLICY delivery_cell_states_worker_functions ON delivery_cell_states TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');
CREATE POLICY delivery_retired_uids_worker_functions ON delivery_retired_uids TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');

-- Records the agent's reply after it wrote a claimed command and read it back
-- (AckAttempt Accept; StatusBinding Bind and Rebind). The cell's command is locked first.
-- Outcomes:
--   acknowledged  the command is acknowledged and the UID bound
--   replayed      the same reply was already recorded under this claim
--   not_current   the claim is not the current, unexpired claim of a pending command of the
--                 cell (an expired one is dropped for good)
--   not_apply     a retirement is confirmed by its cleanup, not by an acknowledgement
--   diverged      the cell holds other manifests under the command's key: the command is
--                 blocked and nothing delivers it again
--   uid_not_bound the UID is not the bound one and the reply does not show the bound one
--                 gone, or the reply names as gone a UID that is not the bound one
--   uid_retired   the UID was replaced earlier and is never bound again
-- The first acknowledgement of the environment in the cell binds the UID it read back. A
-- reply that shows the bound UID gone retires it, forgets the status taken from it, keeps
-- the accepted sequence and binds the new one. The command's lock serializes every binding
-- of the environment in the cell: only one command of the pair is pending.
CREATE FUNCTION delivery_acknowledge_command(p_cell_id TEXT, p_id UUID, p_claim_id UUID,
    p_resource_uid TEXT, p_generation BIGINT, p_snapshot_digest TEXT, p_replaces_uid TEXT)
RETURNS TEXT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    cmd public.delivery_commands;
    st  public.delivery_cell_states;
BEGIN
    -- p_replaces_uid is the one argument that may be NULL: the reply shows no UID gone.
    IF num_nulls(p_cell_id, p_id, p_claim_id, p_resource_uid, p_generation, p_snapshot_digest) > 0 THEN
        RAISE EXCEPTION 'delivery_acknowledge_command takes no NULL argument but p_replaces_uid'
            USING ERRCODE = 'LD006';
    END IF;
    IF p_resource_uid = '' OR p_generation < 1 OR p_snapshot_digest !~ '^[0-9a-f]{64}$'
       OR p_replaces_uid = '' OR p_replaces_uid = p_resource_uid THEN
        RAISE EXCEPTION 'delivery_acknowledge_command: an empty UID, a generation below 1, a digest that is not hex SHA-256, or a UID replacing itself'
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
                    AND cmd.snapshot_digest = p_snapshot_digest, false)
           AND cmd.acked_replaces_uid IS NOT DISTINCT FROM p_replaces_uid THEN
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

    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = cmd.environment_uid AND s.cell_id = cmd.cell_id;
    -- A reply that names a UID gone must name the bound one, and only to bind another.
    IF p_replaces_uid IS NOT NULL AND NOT COALESCE(FOUND AND st.bound_uid = p_replaces_uid, false) THEN
        RETURN 'uid_not_bound';
    END IF;
    IF NOT FOUND OR st.bound_uid <> p_resource_uid THEN
        IF FOUND AND p_replaces_uid IS NULL THEN
            RETURN 'uid_not_bound';
        END IF;
        IF EXISTS (SELECT 1 FROM public.delivery_retired_uids r
                   WHERE r.environment_uid = cmd.environment_uid AND r.cell_id = cmd.cell_id
                     AND r.resource_uid = p_resource_uid) THEN
            RETURN 'uid_retired';
        END IF;
        IF st.environment_uid IS NULL THEN
            INSERT INTO public.delivery_cell_states (environment_uid, cell_id, tenant_id, bound_uid,
                acked_epoch, acked_revision, bound_at, updated_at)
            VALUES (cmd.environment_uid, cmd.cell_id, cmd.tenant_id, p_resource_uid,
                cmd.placement_epoch, cmd.revision, clock_timestamp(), clock_timestamp());
        ELSE
            INSERT INTO public.delivery_retired_uids (environment_uid, cell_id, tenant_id, resource_uid)
            VALUES (cmd.environment_uid, cmd.cell_id, cmd.tenant_id, st.bound_uid);
            UPDATE public.delivery_cell_states s
            SET bound_uid = p_resource_uid, status_uid = NULL, status_epoch = NULL, status_revision = NULL,
                status_generation = NULL, status_observed_generation = NULL, status_ready = false,
                status_digest = NULL, status_received_at = NULL,
                bound_at = clock_timestamp(), updated_at = clock_timestamp()
            WHERE s.environment_uid = cmd.environment_uid AND s.cell_id = cmd.cell_id;
        END IF;
    END IF;

    -- The acknowledged key only grows: only the newest command of the pair is pending.
    UPDATE public.delivery_cell_states s
    SET acked_epoch = cmd.placement_epoch, acked_revision = cmd.revision, updated_at = clock_timestamp()
    WHERE s.environment_uid = cmd.environment_uid AND s.cell_id = cmd.cell_id;
    -- The claim stays on the acknowledged command, so the same reply sent again is recognised.
    UPDATE public.delivery_commands c
    SET state = 'acknowledged', acked_resource_uid = p_resource_uid, acked_generation = p_generation,
        acked_replaces_uid = p_replaces_uid,
        completed_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE c.id = p_id;
    RETURN 'acknowledged';
END
$$;

-- Accepts one status of an environment's EnvironmentRelease in the cell (StatusBinding
-- Receive). The status names a key (epoch and revision); the decision is taken with that
-- key's apply command and the cell state locked, in the order the acknowledgement locks
-- them, so it sees every acknowledgement either whole or not at all: no acknowledgement can
-- commit between what the decision reads. A key has at most one apply command
-- (delivery_commands_key). Outcomes:
--   accepted  the key's command is acknowledged under the status's UID with its digest, the
--             UID is still bound, the epoch is the acknowledged one and the sequence is
--             above the last one accepted
--   ahead     the key's command is still pending with the status's digest, the UID is not
--             retired and the sequence is above the last one accepted: the acknowledgement
--             can still come, and the agent reports it again after it
--   stale     anything else, which no later call can accept
CREATE FUNCTION delivery_report_status(p_cell_id TEXT, p_environment_uid UUID, p_resource_uid TEXT,
    p_seq BIGINT, p_epoch BIGINT, p_revision BIGINT, p_generation BIGINT, p_observed_generation BIGINT,
    p_ready BOOLEAN, p_snapshot_digest TEXT)
RETURNS TEXT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    cmd public.delivery_commands;
    st  public.delivery_cell_states;
BEGIN
    IF num_nulls(p_cell_id, p_environment_uid, p_resource_uid, p_seq, p_epoch, p_revision, p_generation,
                 p_observed_generation, p_ready, p_snapshot_digest) > 0 THEN
        RAISE EXCEPTION 'delivery_report_status takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_resource_uid = '' OR p_seq < 1 OR p_epoch < 1 OR p_revision < 1
       OR p_snapshot_digest !~ '^[0-9a-f]{64}$' THEN
        RAISE EXCEPTION 'delivery_report_status: an empty UID, a sequence, epoch or revision below 1, or a digest that is not hex SHA-256'
            USING ERRCODE = 'LD006';
    END IF;
    -- FOR KEY SHARE waits for an acknowledgement of the command (FOR UPDATE) and lets the
    -- outbox's own updates of a pending command through: a pending command can only be
    -- acknowledged, and a command that left pending never changes again.
    SELECT * INTO cmd FROM public.delivery_commands c
    WHERE c.environment_uid = p_environment_uid AND c.cell_id = p_cell_id
      AND c.placement_epoch = p_epoch AND c.revision = p_revision AND c.kind = 'apply'
    FOR KEY SHARE;
    IF NOT FOUND THEN
        RETURN 'stale';
    END IF;
    SELECT * INTO st FROM public.delivery_cell_states s
    WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id
    FOR UPDATE;
    IF FOUND AND st.accepted_seq >= p_seq THEN
        RETURN 'stale';
    END IF;
    IF cmd.state = 'pending' THEN
        IF cmd.snapshot_digest = p_snapshot_digest
           AND NOT EXISTS (SELECT 1 FROM public.delivery_retired_uids r
                           WHERE r.environment_uid = p_environment_uid AND r.cell_id = p_cell_id
                             AND r.resource_uid = p_resource_uid) THEN
            RETURN 'ahead';
        END IF;
        RETURN 'stale';
    END IF;
    -- An acknowledged command left a cell state behind in the same transaction.
    IF NOT COALESCE(cmd.state = 'acknowledged' AND cmd.acked_resource_uid = p_resource_uid
                    AND cmd.snapshot_digest = p_snapshot_digest
                    AND st.bound_uid = p_resource_uid AND st.acked_epoch = p_epoch, false) THEN
        RETURN 'stale';
    END IF;
    UPDATE public.delivery_cell_states s
    SET accepted_seq = p_seq, status_uid = p_resource_uid, status_epoch = p_epoch,
        status_revision = p_revision, status_generation = p_generation,
        status_observed_generation = p_observed_generation, status_ready = p_ready,
        status_digest = p_snapshot_digest, status_received_at = clock_timestamp(),
        updated_at = clock_timestamp()
    WHERE s.environment_uid = p_environment_uid AND s.cell_id = p_cell_id;
    RETURN 'accepted';
END
$$;

-- Privileges, as in 000092: the serving roles read these tables in a tenant's scope and
-- write none of them; the worker role, which serves the cells' agents, executes the two
-- functions above, which see every tenant through the policies on session_user.
REVOKE ALL ON delivery_cell_states, delivery_retired_uids FROM PUBLIC;
REVOKE ALL ON FUNCTION delivery_acknowledge_command(TEXT, UUID, UUID, TEXT, BIGINT, TEXT, TEXT),
    delivery_report_status(TEXT, UUID, TEXT, BIGINT, BIGINT, BIGINT, BIGINT, BIGINT, BOOLEAN, TEXT)
    FROM PUBLIC;
REVOKE ALL ON delivery_cell_states, delivery_retired_uids FROM loop_runtime_worker;
GRANT SELECT ON delivery_cell_states, delivery_retired_uids TO loop_runtime_worker;
GRANT EXECUTE ON FUNCTION delivery_acknowledge_command(TEXT, UUID, UUID, TEXT, BIGINT, TEXT, TEXT),
    delivery_report_status(TEXT, UUID, TEXT, BIGINT, BIGINT, BIGINT, BIGINT, BIGINT, BOOLEAN, TEXT)
    TO loop_runtime_worker;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'REVOKE ALL ON delivery_cell_states, delivery_retired_uids FROM loop_console';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'REVOKE ALL ON delivery_cell_states, delivery_retired_uids FROM loop_runtime_api';
        EXECUTE 'GRANT SELECT ON delivery_cell_states, delivery_retired_uids TO loop_runtime_api';
    END IF;
END
$$;

COMMIT;
