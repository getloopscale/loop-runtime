-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Project deletion runs off the request (#1011), and the tenant image repositories it
-- leaves are deleted (#1018).
--
-- project_deletions holds one operation per DELETE of a project or of one of its
-- environments. The request pool writes it under the tenant's policy and answers 202; the
-- deletion worker on the leader takes due operations across tenants as loop_runtime_worker,
-- runs every step again on each attempt (each is idempotent), and backs off on a failure.
-- One operation at most is active per project and environment, so a repeated DELETE finds
-- the running one and answers with it. The row outlives the project it deletes: the status
-- URL keeps answering after the project row is gone.
--
-- registry_repository_deletions is the queue of tenant image repositories to delete, keyed
-- by their path under the registry prefix (<tenant>/<project>-<app>). A team purge and the
-- sweep of deleted projects write it; the registry loop drains it. It has no foreign key to
-- tenants, because a team purge deletes the tenant in the same transaction that queues its
-- repositories. A drained row keeps deleted_at, so the sweep does not queue a repository
-- again unless a build pushed to it after it was deleted.

BEGIN;

CREATE TABLE IF NOT EXISTS project_deletions (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id       TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    -- projects.id when the delete was asked; no foreign key, the last step deletes it.
    project_id      TEXT NOT NULL,
    project_name    TEXT NOT NULL,
    -- '' deletes the whole project; a name deletes that one environment.
    environment     TEXT NOT NULL DEFAULT '',
    -- The environments to delete, read when the delete was asked. A retry deletes these
    -- even after their environment_targets rows are gone.
    environments    TEXT[] NOT NULL DEFAULT '{}',
    state           TEXT NOT NULL DEFAULT 'deleting' CHECK (state IN ('deleting', 'deleted')),
    step            TEXT NOT NULL DEFAULT '',
    attempts        INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error      TEXT NOT NULL DEFAULT '',
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- Set while a worker runs an attempt; another worker leaves the row until it passes.
    lease_until     TIMESTAMPTZ,
    requested_by    TEXT NOT NULL,
    correlation_id  TEXT NOT NULL DEFAULT '',
    requested_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at    TIMESTAMPTZ,
    CHECK ((state = 'deleted') = (completed_at IS NOT NULL))
);

-- A repeated DELETE finds the active operation instead of starting a second one.
CREATE UNIQUE INDEX IF NOT EXISTS uq_project_deletions_active
    ON project_deletions (tenant_id, project_id, environment)
    WHERE state = 'deleting';

-- The worker takes the due operations, oldest first.
CREATE INDEX IF NOT EXISTS idx_project_deletions_due
    ON project_deletions (next_attempt_at)
    WHERE state = 'deleting';

-- A project's list entry and the build guard read the active operation by name.
CREATE INDEX IF NOT EXISTS idx_project_deletions_by_name
    ON project_deletions (tenant_id, project_name)
    WHERE state = 'deleting';

ALTER TABLE project_deletions ENABLE ROW LEVEL SECURITY;
ALTER TABLE project_deletions FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS project_deletions_tenant_isolation ON project_deletions;
CREATE POLICY project_deletions_tenant_isolation ON project_deletions
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

CREATE TABLE IF NOT EXISTS registry_repository_deletions (
    -- The repository under the registry prefix: <tenant>/<project>-<app>.
    repository_path TEXT PRIMARY KEY,
    tenant_id       TEXT NOT NULL,
    project_name    TEXT NOT NULL,
    reason          TEXT NOT NULL CHECK (reason IN ('project', 'team', 'sweep')),
    requested_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    attempts        INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_error      TEXT NOT NULL DEFAULT '',
    deleted_at      TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_registry_repository_deletions_due
    ON registry_repository_deletions (next_attempt_at)
    WHERE deleted_at IS NULL;

-- Only the worker role reads or writes the queue: no request runs on behalf of a tenant
-- here, and the policy for every other role matches nothing.
ALTER TABLE registry_repository_deletions ENABLE ROW LEVEL SECURITY;
ALTER TABLE registry_repository_deletions FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS registry_repository_deletions_tenant_isolation ON registry_repository_deletions;
CREATE POLICY registry_repository_deletions_tenant_isolation ON registry_repository_deletions
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_worker') THEN
        EXECUTE 'DROP POLICY IF EXISTS project_deletions_worker_cross_tenant ON project_deletions';
        EXECUTE 'CREATE POLICY project_deletions_worker_cross_tenant ON project_deletions '
             || 'TO loop_runtime_worker USING (true) WITH CHECK (true)';
        EXECUTE 'DROP POLICY IF EXISTS registry_repository_deletions_worker_cross_tenant ON registry_repository_deletions';
        EXECUTE 'CREATE POLICY registry_repository_deletions_worker_cross_tenant ON registry_repository_deletions '
             || 'TO loop_runtime_worker USING (true) WITH CHECK (true)';
    END IF;
END
$$;
GRANT SELECT, INSERT, UPDATE, DELETE ON project_deletions TO loop_runtime_worker;
GRANT SELECT, INSERT, UPDATE, DELETE ON registry_repository_deletions TO loop_runtime_worker;

COMMIT;
