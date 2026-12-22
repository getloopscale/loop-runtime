-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The delivery outbox of the cell delivery path (#1094, phase 5 of #1062; the protocol is
-- formal/delivery/DeliveryProtocol.tla and AckAttempt.tla).
--
-- delivery_environments gives each environment an immutable UUID and holds its revision
-- counter, its placement epoch and the operation in flight. No role that serves requests
-- or agents may delete a row: recreating an environment with the same name gets a new
-- UUID, and the counters of the old one stay.
--
-- delivery_revisions holds each delivery revision with its normalized snapshot. A revision
-- is immutable: no role that serves requests or agents may update or delete it. The
-- operation that asked for it is idempotent by operation_id within the environment.
--
-- delivery_commands is the outbox: what a cell must write for a revision. A revision, its
-- snapshot and its command are written in one transaction, under the environment's row
-- lock, and a new operation starts only when the previous one settled or when it is the
-- compensation of the operation in flight. A cell's agent claims a pending command under a
-- lease; the claim has its own identity, and only the current, unexpired claim may defer
-- or fail the command. A claim found expired loses its identity for good. Leases are
-- measured on the database's clock. A new revision supersedes the pending command of the
-- same environment and cell: at most one command per environment and cell is pending.
-- Time only decides when a claim may be taken again; it never confirms anything.

BEGIN;

CREATE TABLE delivery_environments (
    environment_uid         UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
-- No foreign key to tenants: the counters must outlive the rows a deletion removes.
    tenant_id               TEXT        NOT NULL,
    project_id              TEXT        NOT NULL,
    environment             TEXT        NOT NULL,
    cell_id                 TEXT        NOT NULL REFERENCES cells(cell_id) ON DELETE RESTRICT,
    placement_epoch         BIGINT      NOT NULL DEFAULT 1 CHECK (placement_epoch >= 1),
    last_revision           BIGINT      NOT NULL DEFAULT 0 CHECK (last_revision >= 0),
-- The operation whose revision has no terminal decision yet.
    inflight_operation_id   UUID,
    inflight_operation_kind TEXT,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at              TIMESTAMPTZ,
    CONSTRAINT delivery_environments_inflight_pair
        CHECK ((inflight_operation_id IS NULL) = (inflight_operation_kind IS NULL)),
    CONSTRAINT delivery_environments_uid_tenant UNIQUE (environment_uid, tenant_id)
);

-- One live environment per name; a deleted one keeps its row and its counters.
CREATE UNIQUE INDEX uq_delivery_environments_live
    ON delivery_environments (tenant_id, project_id, environment)
    WHERE deleted_at IS NULL;

CREATE TABLE delivery_revisions (
    environment_uid UUID        NOT NULL,
    revision        BIGINT      NOT NULL CHECK (revision >= 1),
    tenant_id       TEXT        NOT NULL,
    placement_epoch BIGINT      NOT NULL CHECK (placement_epoch >= 1),
    cell_id         TEXT        NOT NULL,
    operation_id    UUID        NOT NULL,
    operation_kind  TEXT        NOT NULL CHECK (operation_kind IN (
        'deploy', 'rollback', 'promote', 'scale', 'domain', 'pause', 'resume',
        'remove_app', 'compensation', 'move', 'delete', 'run_definition')),
-- The canonical digest of what the operation asked for: the same operation_id with
-- another digest is a different request and is refused.
    request_digest  TEXT        NOT NULL CHECK (request_digest ~ '^[0-9a-f]{64}$'),
    snapshot        BYTEA       NOT NULL,
    snapshot_digest TEXT        NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (environment_uid, revision),
    CONSTRAINT delivery_revisions_environment
        FOREIGN KEY (environment_uid, tenant_id)
        REFERENCES delivery_environments (environment_uid, tenant_id) ON DELETE RESTRICT,
    CONSTRAINT delivery_revisions_operation UNIQUE (environment_uid, operation_id),
    CONSTRAINT delivery_revisions_snapshot_digest CHECK (snapshot_digest = encode(sha256(snapshot), 'hex')),
-- What a command must match of the revision it carries.
    CONSTRAINT delivery_revisions_command_key
        UNIQUE (environment_uid, revision, tenant_id, placement_epoch, cell_id, snapshot_digest)
);

CREATE TABLE delivery_commands (
    id               UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id        TEXT        NOT NULL,
    environment_uid  UUID        NOT NULL,
-- The cell the command is for. An apply goes to the revision's cell; a retirement goes to
-- a cell the environment left.
    cell_id          TEXT        NOT NULL REFERENCES cells(cell_id) ON DELETE RESTRICT,
    placement_epoch  BIGINT      NOT NULL CHECK (placement_epoch >= 1),
    revision         BIGINT      NOT NULL CHECK (revision >= 1),
    revision_cell_id TEXT        NOT NULL,
    kind             TEXT        NOT NULL CHECK (kind IN ('apply', 'retire')),
    snapshot_digest  TEXT        NOT NULL,
    state            TEXT        NOT NULL DEFAULT 'pending'
                     CHECK (state IN ('pending', 'acknowledged', 'superseded', 'failed')),
-- The current claim: its identity and when it stops being current. A claim that passed
-- claim_expires_at can be replaced by a new one and has no authority left.
    claim_id         UUID,
    claim_expires_at TIMESTAMPTZ,
    attempts         INTEGER     NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_error       TEXT        NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at     TIMESTAMPTZ,
    CONSTRAINT delivery_commands_claim_pair CHECK ((claim_id IS NULL) = (claim_expires_at IS NULL)),
    CONSTRAINT delivery_commands_completed CHECK ((state = 'pending') = (completed_at IS NULL)),
    CONSTRAINT delivery_commands_revision
        FOREIGN KEY (environment_uid, revision, tenant_id, placement_epoch, revision_cell_id, snapshot_digest)
        REFERENCES delivery_revisions (environment_uid, revision, tenant_id, placement_epoch, cell_id, snapshot_digest)
        ON DELETE RESTRICT,
    CONSTRAINT delivery_commands_apply_cell CHECK (kind <> 'apply' OR cell_id = revision_cell_id),
    CONSTRAINT delivery_commands_key UNIQUE (environment_uid, cell_id, placement_epoch, revision, kind)
);

-- At most one pending command per environment and cell: the newest one recorded.
CREATE UNIQUE INDEX uq_delivery_commands_pending
    ON delivery_commands (environment_uid, cell_id)
    WHERE state = 'pending';

-- A cell's agent takes its due commands.
CREATE INDEX idx_delivery_commands_due
    ON delivery_commands (cell_id, next_attempt_at)
    WHERE state = 'pending';

ALTER TABLE delivery_environments ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_environments FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_revisions ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_revisions FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_commands ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_commands FORCE ROW LEVEL SECURITY;

CREATE POLICY delivery_environments_tenant_isolation ON delivery_environments
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY delivery_revisions_tenant_isolation ON delivery_revisions
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY delivery_commands_tenant_isolation ON delivery_commands
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- Privileges. 000062 grants the request role SELECT, INSERT, UPDATE and DELETE on every new
-- table by default, and 000063 the same to loop_console. These tables take all of it back
-- and grant only what the outbox writes: SELECT and INSERT, and UPDATE on the columns it
-- moves (an environment's counter and operation in flight, a command's state, claim and
-- schedule). No serving role deletes a row, rewrites a revision, or changes an
-- environment's identity or placement. The request role records revisions under the
-- tenant's policy; the worker role records them for the platform's own operations and
-- serves the agents of every cell, across tenants, with the cell bound by each statement.
REVOKE ALL ON delivery_environments, delivery_revisions, delivery_commands FROM PUBLIC;
REVOKE ALL ON delivery_environments, delivery_revisions, delivery_commands FROM loop_runtime_worker;
GRANT SELECT, INSERT ON delivery_environments, delivery_revisions, delivery_commands TO loop_runtime_worker;
GRANT UPDATE (last_revision, inflight_operation_id, inflight_operation_kind)
    ON delivery_environments TO loop_runtime_worker;
GRANT UPDATE (state, claim_id, claim_expires_at, attempts, next_attempt_at, last_error, updated_at, completed_at)
    ON delivery_commands TO loop_runtime_worker;
CREATE POLICY delivery_environments_worker_cross_tenant ON delivery_environments
    TO loop_runtime_worker USING (true) WITH CHECK (true);
CREATE POLICY delivery_revisions_worker_cross_tenant ON delivery_revisions
    TO loop_runtime_worker USING (true) WITH CHECK (true);
CREATE POLICY delivery_commands_worker_cross_tenant ON delivery_commands
    TO loop_runtime_worker USING (true) WITH CHECK (true);

-- The request role and loop_console exist where the role split is provisioned.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'REVOKE ALL ON delivery_environments, delivery_revisions, delivery_commands FROM loop_console';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'REVOKE ALL ON delivery_environments, delivery_revisions, delivery_commands FROM loop_runtime_api';
        EXECUTE 'GRANT SELECT, INSERT ON delivery_environments, delivery_revisions, delivery_commands TO loop_runtime_api';
        EXECUTE 'GRANT UPDATE (last_revision, inflight_operation_id, inflight_operation_kind) '
             || 'ON delivery_environments TO loop_runtime_api';
        EXECUTE 'GRANT UPDATE (state, claim_id, claim_expires_at, attempts, next_attempt_at, last_error, '
             || 'updated_at, completed_at) ON delivery_commands TO loop_runtime_api';
    END IF;
END
$$;

COMMIT;
