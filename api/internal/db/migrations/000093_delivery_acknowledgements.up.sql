-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Verified acknowledgements and status with a durable sequence (#1094, phase 5 of #1062;
-- formal/delivery/AckAttempt.tla and StatusBinding.tla).
--
-- A command is acknowledged only by its current, unexpired claim, with the key, the
-- snapshot digest and the resource UID the agent read back from the cell. A read-back
-- digest that differs from the command's blocks the command.
--
-- delivery_cell_states holds, per environment and cell, the UID of the EnvironmentRelease
-- the API bound on the first acknowledgement, the newest key acknowledged, and the last
-- status accepted. A status is accepted only from the bound UID, for the acknowledged
-- epoch, for a key already acknowledged, and with a sequence above the last one accepted.
-- The cell reserves that sequence in a durable record outside the resource, so a
-- recreated resource continues above it. A new UID is bound only when the agent shows the
-- bound one is gone; the old UID is retired for good and the status taken from it is
-- forgotten, while the accepted sequence stays.

BEGIN;

ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_state_check;
ALTER TABLE delivery_commands ADD CONSTRAINT delivery_commands_state_check
    CHECK (state IN ('pending', 'acknowledged', 'superseded', 'failed', 'blocked'));
ALTER TABLE delivery_commands
    ADD COLUMN acked_resource_uid TEXT,
    ADD COLUMN acked_generation   BIGINT,
    ADD CONSTRAINT delivery_commands_acked_check
        CHECK ((state = 'acknowledged') = (acked_resource_uid IS NOT NULL AND acked_generation IS NOT NULL));

CREATE TABLE delivery_cell_states (
    environment_uid            UUID        NOT NULL REFERENCES delivery_environments(environment_uid) ON DELETE RESTRICT,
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
    bound_at                   TIMESTAMPTZ NOT NULL,
    updated_at                 TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (environment_uid, cell_id),
-- What was accepted last came from the bound UID (StatusBinding AcceptedFromBound).
    CONSTRAINT delivery_cell_states_status_from_bound CHECK (status_uid IS NULL OR status_uid = bound_uid),
    CHECK (status_uid IS NOT NULL OR NOT status_ready)
);

CREATE TABLE delivery_retired_uids (
    environment_uid UUID        NOT NULL REFERENCES delivery_environments(environment_uid) ON DELETE RESTRICT,
    cell_id         TEXT        NOT NULL,
    tenant_id       TEXT        NOT NULL,
    resource_uid    TEXT        NOT NULL,
    retired_at      TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (environment_uid, cell_id, resource_uid)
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

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_worker') THEN
        EXECUTE 'CREATE POLICY delivery_cell_states_worker_cross_tenant ON delivery_cell_states '
             || 'TO loop_runtime_worker USING (true) WITH CHECK (true)';
        EXECUTE 'CREATE POLICY delivery_retired_uids_worker_cross_tenant ON delivery_retired_uids '
             || 'TO loop_runtime_worker USING (true) WITH CHECK (true)';
    END IF;
END
$$;
GRANT SELECT, INSERT, UPDATE ON delivery_cell_states TO loop_runtime_worker;
GRANT SELECT, INSERT ON delivery_retired_uids TO loop_runtime_worker;

COMMIT;
