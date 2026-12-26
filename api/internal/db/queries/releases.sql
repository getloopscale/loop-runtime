-- queries/releases.sql — sqlc query definitions for the releases table.
--
-- T1.1 of plan 2026-05-29-sqlc-migration-plan v1.2 (Phase 1
-- pilot — M07 Rekor URL persistence 3-layer bug site, commit b3375ed0).
--
-- Per ADR-1 D2 (pgx/v5) + D3 (emit_methods_with_db_argument) + D6
-- (schema=schema.gen.sql) + EC-3 (snake_case JSON tags via sqlc.yaml).
--
-- Every multi-tenant SELECT / UPDATE / DELETE carries `tenant_id` predicate
-- per platform-security-engineer condition 1 + M-1 + M-2 (enforced by
-- cmd/loop-runtime-ops/internal/quality/tenantpredicate gate).
--
-- Initial query set (5/13 total — remaining 8 queries added incrementally as
-- callers migrate per T1.1 sub-step):
--   - InsertRelease         (Create + RETURNING)
--   - GetReleaseByID        (cross-tenant; used by reaper/internal)
--   - GetReleaseByIDForTenant (tenant-isolated)
--   - UpdateReleaseStatus   (state machine integration; wrapper layer
--                            calls releaseMachine.SafeTransition before
--                            invoking this UPDATE per D4)
--   - GetActiveByEnv        (canonical per-env active release query)
--
-- The M07 bug-class column `image_attestation_rekor_url` is included in
-- every column list — sqlc enforces compile-time consistency.

-- name: InsertRelease :one
-- project_ref is the project of the release's build, which the build took from
-- the project row of its name when it was submitted (#909, migration 000086).
INSERT INTO releases (
  id,
  build_id,
  tenant_id,
  project_id,
  environment,
  status,
  correlation_id,
  created_by,
  created_at,
  git_commit,
  git_mirror_status,
  apps,
  artifacts,
  side_effects,
  image_digest,
  image_signature,
  image_signed_at,
  image_attestation_rekor_url,
  project_ref
) VALUES (
  $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18,
  (SELECT b.project_ref FROM builds b WHERE b.id = $2 AND b.tenant_id = $3)
)
RETURNING *;

-- tenantpredicate:exempt
-- name: GetReleaseByID :one
-- Cross-tenant lookup; used by background reapers + internal admin paths.
-- Multi-tenant isolation guaranteed by callers (release IDs are non-guessable).
SELECT * FROM releases WHERE id = $1;

-- name: GetReleaseByIDForTenant :one
-- Tenant-isolated lookup; the canonical "user requests release by ID" path.
SELECT * FROM releases
WHERE id = $1 AND tenant_id = $2;

-- name: UpdateReleaseStatus :one
-- Updates status + optional context (correlation_id propagation).
-- The wrapper layer MUST call releaseMachine.SafeTransition BEFORE invoking
-- this UPDATE per D4 (state-machine invariant preserved at store layer).
UPDATE releases
SET status = $1
WHERE id = $2 AND tenant_id = $3
RETURNING *;

-- name: GetActiveByEnv :one
-- Returns the currently-ACTIVE release for a (tenant, project, environment)
-- tuple. There is at most one ACTIVE release per env at any time (invariant
-- enforced by the state machine + the WHERE clause below).
SELECT * FROM releases
WHERE tenant_id = $1
  AND project_id = $2
  AND environment = $3
  AND status = 'ACTIVE'
ORDER BY created_at DESC
LIMIT 1;

-- name: GetPreviousRelease :one
-- Returns the most-recent SUPERSEDED-or-ROLLED-BACK release for a (tenant,
-- project, env) tuple — the canonical "what should we rollback to?" query.
-- Only the releases of the project that has the name now: a deleted project's
-- releases keep the name in project_id but lost their project_ref (#909).
SELECT * FROM releases
WHERE releases.tenant_id = sqlc.arg(tenant_id)
  AND project_ref = (SELECT p.id FROM projects p
                      WHERE p.tenant_id = sqlc.arg(tenant_id) AND p.name = sqlc.arg(project_id))
  AND environment = sqlc.arg(environment)
  AND status IN ('SUPERSEDED', 'ROLLED_BACK')
ORDER BY created_at DESC
LIMIT 1;

-- tenantpredicate:exempt
-- name: GetLatestByBuildID :one
-- Returns the most-recent release for a given build_id. Used by the release
-- inspector (T4.4 of plan 2026-05-28-meet-001) + reconcile loop. Cross-tenant
-- because build IDs are globally unique and the caller validates tenant
-- ownership before invoking.
SELECT * FROM releases
WHERE build_id = $1
ORDER BY created_at DESC
LIMIT 1;

-- name: ListReleasesByEnv :many
-- Paginated list of releases for a (tenant, project, env) tuple. Includes
-- ARCHIVED unless caller filters. Limit is enforced at the caller.
-- Same project scope as GetPreviousRelease: the rollback lookup by build id
-- reads it, and must not find a deleted project's release (#909).
SELECT * FROM releases
WHERE releases.tenant_id = sqlc.arg(tenant_id)
  AND project_ref = (SELECT p.id FROM projects p
                      WHERE p.tenant_id = sqlc.arg(tenant_id) AND p.name = sqlc.arg(project_id))
  AND environment = sqlc.arg(environment)
ORDER BY created_at DESC
LIMIT sqlc.arg('limit');

-- name: SetReleaseGitCommit :one
-- Records the git commit SHA on a release after the gitops push completes.
-- Idempotent: re-applying with the same value is a no-op.
UPDATE releases
SET git_commit = $1
WHERE id = $2 AND tenant_id = $3
RETURNING *;

-- name: AppendReleaseSideEffect :one
-- Merges a JSON object into the release's side_effects column using the
-- jsonb `||` concat operator. Repeated keys overwrite; others preserve.
-- Used by the reconcile reaper to capture transition reasons (T4.1 of plan
-- 2026-04-platform-fix-all-issues).
UPDATE releases
SET side_effects = COALESCE(side_effects, '{}'::jsonb) || $1::jsonb
WHERE id = $2 AND tenant_id = $3
RETURNING *;

-- name: LockReleaseStatusesByEnv :many
-- The statuses of the releases of a (tenant, project, env) tuple, each row
-- locked. The project-delete cascade reads them so the release state machine,
-- not SQL, decides which of them move to CANCELLED. The rows are locked in id
-- order, as the end of a delivery operation locks them: the delivery path does
-- not take the environment lock, and a status read unlocked could change
-- before the cancel, leaving a release of a deleted project ACTIVE.
SELECT status FROM releases
WHERE tenant_id = $1
  AND project_id = $2
  AND environment = $3
ORDER BY id
FOR UPDATE;

-- name: CancelReleasesByEnv :many
-- Cancels the releases of a (tenant, project, env) tuple whose status is in
-- from_statuses. The caller computes from_statuses from the release state
-- machine (ProjectDeleted edges), so the transition table never leaks here.
UPDATE releases
SET status = 'CANCELLED'
WHERE tenant_id = @tenant_id
  AND project_id = @project_id
  AND environment = @environment
  AND status = ANY(@from_statuses::text[])
RETURNING id;

-- tenantpredicate:exempt
-- name: FindPendingReleasesByCell :many
-- Cell-scoped reaper query: returns PENDING releases in a cell, or in every cell
-- when the cell is empty (how the API runs its loops, #447). The cell_id
-- filter provides the multi-cell isolation (callers are reapers; they intentionally
-- scan across tenants within a cell). Roadmap 03 multi-cell.
SELECT * FROM releases
WHERE (sqlc.arg(cell_id)::text = '' OR cell_id = sqlc.arg(cell_id))
  AND status = 'PENDING'
ORDER BY created_at ASC
LIMIT 100;

-- tenantpredicate:exempt
-- name: FindActiveReleasesByCell :many
-- Cell-scoped convergence-loop health query. DISTINCT ON returns the most-
-- recent ACTIVE release per (tenant, project, env). MEET-2026-03-31-023 T1-4.
SELECT DISTINCT ON (tenant_id, project_id, environment)
       *
FROM releases
WHERE (sqlc.arg(cell_id)::text = '' OR cell_id = sqlc.arg(cell_id))
  AND status = 'ACTIVE'
ORDER BY tenant_id, project_id, environment, created_at DESC
LIMIT 100;

-- name: FindPendingReleasesByTenantEnv :many
-- Callback-driven activation path (CODE-SCAN-001 fix). Tenant-scoped and
-- per-env, more efficient than the cell-scoped FindPendingReleases when a
-- specific build's callback fires.
SELECT * FROM releases
WHERE tenant_id = $1
  AND environment = $2
  AND status = 'PENDING'
ORDER BY created_at ASC
LIMIT 100;

-- name: ListLatestActiveReleasePerEnv :many
-- The most recent ACTIVE release of each (project, environment) of a tenant:
-- the dashboard's per-environment last-deploy KPI. Two projects share
-- environment names, so the project is part of the key. deployed_at is when
-- the release became active: the end of the last rollback that ended on it,
-- or its creation when no rollback did. git_commit is the
-- GitOps repository commit; source_commit is the commit the user deployed (the
-- release's build), NULL when that build is gone.
SELECT DISTINCT ON (r.project_id, r.environment) r.project_id, r.environment, r.git_commit,
       b.commit_sha AS source_commit,
       COALESCE((SELECT max(rb.finished_at) FROM rollbacks rb
                 WHERE rb.tenant_id = $1 AND rb.to_release_id = r.id AND rb.status = 'SUCCEEDED'),
                r.created_at)::timestamptz AS deployed_at
FROM releases r
LEFT JOIN builds b ON b.id = r.build_id AND b.tenant_id = r.tenant_id
WHERE r.tenant_id = $1 AND r.status = 'ACTIVE'
ORDER BY r.project_id, r.environment, r.created_at DESC;

-- name: ListLatestReleaseStatusByBuild :many
-- The status of the latest release each of the given builds has in its own
-- environment. A release that a promotion created elsewhere from the same
-- build is left out by the join on environment: it says nothing about how the
-- deploy of the build itself did. A build with no release has no row.
SELECT DISTINCT ON (r.build_id) r.build_id, r.status
FROM releases r
JOIN builds b ON b.id = r.build_id AND b.environment = r.environment
WHERE r.tenant_id = sqlc.arg(tenant_id)
  AND r.build_id = ANY(sqlc.arg(build_ids)::text[])
ORDER BY r.build_id, r.created_at DESC;
