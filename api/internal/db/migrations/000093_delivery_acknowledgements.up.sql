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

BEGIN;

ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_state_check;
ALTER TABLE delivery_commands ADD CONSTRAINT delivery_commands_state_check
    CHECK (state IN ('pending', 'acknowledged', 'superseded', 'failed', 'blocked'));
ALTER TABLE delivery_commands
    ADD COLUMN acked_resource_uid TEXT,
    ADD COLUMN acked_generation   BIGINT,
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

-- Privileges, as in 000092: the worker role serves the cells' agents and is the only one
-- that acknowledges, binds and accepts statuses. It never deletes a row, never rewrites a
-- retired UID, and moves only the columns of a cell state that the protocol moves. The
-- request role reads statuses and nothing else.
REVOKE ALL ON delivery_cell_states, delivery_retired_uids FROM PUBLIC;
REVOKE ALL ON delivery_cell_states, delivery_retired_uids FROM loop_runtime_worker;
GRANT SELECT, INSERT ON delivery_cell_states, delivery_retired_uids TO loop_runtime_worker;
GRANT UPDATE (bound_uid, acked_epoch, acked_revision, accepted_seq, status_uid, status_epoch,
    status_revision, status_generation, status_observed_generation, status_ready, status_digest,
    status_received_at, bound_at, updated_at)
    ON delivery_cell_states TO loop_runtime_worker;
GRANT UPDATE (acked_resource_uid, acked_generation) ON delivery_commands TO loop_runtime_worker;
CREATE POLICY delivery_cell_states_worker_cross_tenant ON delivery_cell_states
    TO loop_runtime_worker USING (true) WITH CHECK (true);
CREATE POLICY delivery_retired_uids_worker_cross_tenant ON delivery_retired_uids
    TO loop_runtime_worker USING (true) WITH CHECK (true);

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
