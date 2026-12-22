-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The delivery outbox of the cell delivery path (#1094, phase 5 of #1062).
--
-- delivery_environments gives each environment an immutable UUID and holds its revision
-- and placement epoch counters. A row is never deleted: recreating an environment with
-- the same name gets a new UUID, and the counters of the old one stay, so nothing a cell
-- still holds for it can be outnumbered by a reused identity.
--
-- delivery_revisions holds each delivery revision with its normalized snapshot. A
-- revision is immutable; the operation that asked for it is idempotent by operation_id
-- within the environment.
--
-- delivery_commands is the outbox: what a cell must write for a revision. The revision,
-- its snapshot and its command are written in one transaction. A cell's agent claims a
-- pending command under a lease; the claim has its own identity, and only the current,
-- unexpired claim may defer or fail the command. A new revision supersedes the pending
-- command of the same environment and cell, so a cell is never handed an older command
-- than the newest one recorded for it: at most one command per environment and cell is
-- pending. Time only decides when a claim may be taken again; it never confirms anything.

BEGIN;

CREATE TABLE delivery_environments (
    environment_uid UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
-- No foreign key to tenants: the counters must outlive the rows a deletion removes.
    tenant_id       TEXT        NOT NULL,
    project_id      TEXT        NOT NULL,
    environment     TEXT        NOT NULL,
    cell_id         TEXT        NOT NULL REFERENCES cells(cell_id) ON DELETE RESTRICT,
    placement_epoch BIGINT      NOT NULL DEFAULT 1 CHECK (placement_epoch >= 1),
    last_revision   BIGINT      NOT NULL DEFAULT 0 CHECK (last_revision >= 0),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at      TIMESTAMPTZ
);

-- One live environment per name; a deleted one keeps its row and its counters.
CREATE UNIQUE INDEX uq_delivery_environments_live
    ON delivery_environments (tenant_id, project_id, environment)
    WHERE deleted_at IS NULL;

CREATE TABLE delivery_revisions (
    environment_uid UUID        NOT NULL REFERENCES delivery_environments(environment_uid) ON DELETE RESTRICT,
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
    snapshot_digest TEXT        NOT NULL CHECK (snapshot_digest = encode(sha256(snapshot), 'hex')),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (environment_uid, revision),
    UNIQUE (environment_uid, operation_id)
);

CREATE TABLE delivery_commands (
    id               UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id        TEXT        NOT NULL,
    environment_uid  UUID        NOT NULL,
    cell_id          TEXT        NOT NULL,
    placement_epoch  BIGINT      NOT NULL CHECK (placement_epoch >= 1),
    revision         BIGINT      NOT NULL CHECK (revision >= 1),
    kind             TEXT        NOT NULL CHECK (kind IN ('apply', 'retire')),
    snapshot_digest  TEXT        NOT NULL CHECK (snapshot_digest ~ '^[0-9a-f]{64}$'),
    state            TEXT        NOT NULL DEFAULT 'pending'
                     CHECK (state IN ('pending', 'acknowledged', 'superseded', 'failed')),
-- The current claim: its identity and when it stops being current. A claim that
-- passed claim_expires_at can be replaced by a new one and has no authority left.
    claim_id         UUID,
    claim_expires_at TIMESTAMPTZ,
    attempts         INTEGER     NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_error       TEXT        NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at     TIMESTAMPTZ,
    CHECK ((claim_id IS NULL) = (claim_expires_at IS NULL)),
    CHECK ((state = 'pending') = (completed_at IS NULL)),
    FOREIGN KEY (environment_uid, revision) REFERENCES delivery_revisions (environment_uid, revision) ON DELETE RESTRICT,
    UNIQUE (environment_uid, cell_id, placement_epoch, revision, kind)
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

-- The agents of every cell are served by the worker role, across tenants; the cell a
-- statement may touch is bound by the statement itself.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_worker') THEN
        EXECUTE 'CREATE POLICY delivery_environments_worker_cross_tenant ON delivery_environments '
             || 'TO loop_runtime_worker USING (true) WITH CHECK (true)';
        EXECUTE 'CREATE POLICY delivery_revisions_worker_cross_tenant ON delivery_revisions '
             || 'TO loop_runtime_worker USING (true) WITH CHECK (true)';
        EXECUTE 'CREATE POLICY delivery_commands_worker_cross_tenant ON delivery_commands '
             || 'TO loop_runtime_worker USING (true) WITH CHECK (true)';
    END IF;
END
$$;
GRANT SELECT, INSERT, UPDATE ON delivery_environments TO loop_runtime_worker;
GRANT SELECT, INSERT ON delivery_revisions TO loop_runtime_worker;
GRANT SELECT, INSERT, UPDATE ON delivery_commands TO loop_runtime_worker;

COMMIT;
