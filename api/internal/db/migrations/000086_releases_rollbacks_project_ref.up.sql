-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- releases.project_ref and rollbacks.project_ref: the project row a release or a rollback
-- was made under (#909). The same model 000085 gave builds (#908).
--
-- Both tables hold the project NAME in project_id, unique only while the project exists. A
-- project deleted and recreated under the same name listed the deleted project's rollbacks as
-- its own, and the release lookups by environment returned the deleted project's releases: a
-- rollback of the new project could name a build or a release of the deleted one and deliver
-- its manifests. project_ref is the immutable projects.id. Deleting the project sets it to
-- NULL, so the rows stay as history (a release keeps its build, a rollback its record) and stop
-- being read under the name. project_id stays for everything keyed by name today (the
-- environment lock, the one-active-release index, environment_targets, GitOps paths).
--
-- Backfill: a release belongs to the project of its build (builds.project_ref, backfilled by
-- 000085), and a rollback to the project of the release it rolled back from. A build detached
-- by 000085 belonged to a deleted predecessor, and its releases stay detached with it.
--
-- builds, projects, releases and rollbacks are under FORCE ROW LEVEL SECURITY, and a migration
-- has no tenant scope, so an UPDATE here would see no rows and change nothing. FORCE is lifted
-- for the backfill alone and restored before COMMIT; the DDL is transactional, so no other
-- session ever sees the tables without it.

BEGIN;

ALTER TABLE releases
  ADD COLUMN project_ref text REFERENCES projects(id) ON DELETE SET NULL;
ALTER TABLE rollbacks
  ADD COLUMN project_ref text REFERENCES projects(id) ON DELETE SET NULL;

ALTER TABLE releases NO FORCE ROW LEVEL SECURITY;
ALTER TABLE rollbacks NO FORCE ROW LEVEL SECURITY;
ALTER TABLE builds NO FORCE ROW LEVEL SECURITY;

UPDATE releases r
   SET project_ref = b.project_ref
  FROM builds b
 WHERE b.id = r.build_id
   AND b.tenant_id = r.tenant_id
   AND b.project_id = r.project_id
   AND b.project_ref IS NOT NULL;

UPDATE rollbacks rb
   SET project_ref = r.project_ref
  FROM releases r
 WHERE r.id = rb.from_release_id
   AND r.tenant_id = rb.tenant_id
   AND r.project_ref IS NOT NULL;

ALTER TABLE builds FORCE ROW LEVEL SECURITY;
ALTER TABLE rollbacks FORCE ROW LEVEL SECURITY;
ALTER TABLE releases FORCE ROW LEVEL SECURITY;

-- The release lookups by environment and the rollback list read by project_ref, newest first.
-- The FKs' ON DELETE SET NULL also find a project's rows through them.
CREATE INDEX idx_releases_project_ref ON releases (project_ref, environment, created_at DESC);
CREATE INDEX idx_rollbacks_project_ref ON rollbacks (project_ref, created_at DESC);

COMMIT;
