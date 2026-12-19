-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- builds.project_ref: the project row a build was submitted under (#908).
--
-- builds.project_id holds the project NAME, unique only while the project exists. A project
-- deleted and recreated under the same name listed the deleted project's builds as its own,
-- and the project list showed the deleted project's last build as the new one's last deploy.
-- project_ref is the immutable projects.id. Deleting the project sets it to NULL, so the
-- deleted project's builds stop being listed under the name and the row itself stays: the
-- monthly build count the plan enforces counts it, and the releases that reference it keep
-- their build. project_id stays as it is for everything keyed by name today (the advisory
-- lock, the one-active-build index, releases, GitOps paths).
--
-- Backfill: a build belongs to the project of its name that existed when it was created. The
-- deploy flow ensures the project row in the same transaction before it inserts the build,
-- so the current project's builds have created_at >= projects.created_at, and a build older
-- than the current project belongs to a deleted predecessor and stays detached.
--
-- builds and projects are under FORCE ROW LEVEL SECURITY, and a migration has no tenant
-- scope, so an UPDATE here would see no rows and change nothing. FORCE is lifted for the
-- backfill alone and restored before COMMIT; the DDL is transactional, so no other session
-- ever sees the tables without it.

BEGIN;

ALTER TABLE builds
  ADD COLUMN project_ref text REFERENCES projects(id) ON DELETE SET NULL;

ALTER TABLE builds NO FORCE ROW LEVEL SECURITY;
ALTER TABLE projects NO FORCE ROW LEVEL SECURITY;

UPDATE builds b
   SET project_ref = p.id
  FROM projects p
 WHERE p.tenant_id = b.tenant_id
   AND p.name = b.project_id
   AND b.created_at >= p.created_at;

ALTER TABLE projects FORCE ROW LEVEL SECURITY;
ALTER TABLE builds FORCE ROW LEVEL SECURITY;

-- The build list, its count and the project summary's latest build all read by project_ref,
-- newest first. The FK's ON DELETE SET NULL also finds a project's builds through it.
CREATE INDEX idx_builds_project_ref ON builds (project_ref, created_at DESC);

COMMIT;
