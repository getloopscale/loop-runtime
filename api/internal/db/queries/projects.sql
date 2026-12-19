-- queries/projects.sql — sqlc query definitions for the projects
-- table.
--
-- T2.1 (Batch A #4) of plan 2026-05-29-sqlc-migration-plan
-- v1.3. Multi-tenant — every query carries `tenant_id` predicate
-- (projects is in TenantOwnedTables). ProjectStore is consumed by 5
-- prod call sites via struct-literal `&store.PostgresProjectStore{DB:
-- dbAdapter}` — preserved in T2.1 #4.
--
-- Schema: projects table has UNIQUE constraint on (tenant_id, name)
-- — re-create with same name surfaces as 23505 unique_violation
-- which the wrapper maps to domain.ErrProjectExists per legacy
-- contract.

-- name: InsertProject :one
-- Caller supplies id (generated via GenerateProjectID() helper).
-- 23505 on (tenant_id, name) UNIQUE → domain.ErrProjectExists in
-- wrapper. Returns the stored creation time, which the create response
-- carries (#411).
INSERT INTO projects (id, tenant_id, name, created_by)
VALUES ($1, $2, $3, $4)
RETURNING created_at;

-- name: EnsureProject :exec
-- Idempotent upsert used by the deploy flow to guarantee the project
-- is registered in the projects table. ON CONFLICT (tenant_id, name)
-- DO NOTHING preserves the original row when a redeploy fires after
-- the project was deleted via `loopscale project delete` and then
-- recreated.
INSERT INTO projects (id, tenant_id, name, created_by)
VALUES ($1, $2, $3, $4)
ON CONFLICT (tenant_id, name) DO NOTHING;

-- name: ListProjectsByTenant :many
-- Returns all projects for a tenant, ordered by name (consistent
-- output for `loopscale project list`).
SELECT id, name, tenant_id, created_by, created_at
FROM projects
WHERE tenant_id = $1
ORDER BY name;

-- name: GetProjectByName :one
-- Tenant-scoped lookup. NoRows → wrapper returns (nil, nil) per
-- legacy contract — caller decides whether absence is an error.
SELECT id, name, tenant_id, created_by, created_at
FROM projects
WHERE tenant_id = $1 AND name = $2;

-- name: ListProjectsWithSummaryByTenant :many
-- Returns all projects for a tenant with per-project summary fields:
--   - environment_count: total env_targets rows (all kinds) scoped to
--     this (tenant_id, project.name) tuple
--   - last_deploy_status_raw: status string of the most recent build
--     (ordered by created_at DESC, id DESC tie-breaker per EC-8) OR
--     empty string when the project has zero builds
--   - last_deploy_at: timestamp of the most recent build (NULL when no
--     builds exist) — T5.3 LIVE-bug fix 2026-06-08; dashboard list page
--     was rendering "—" for every project's Last deploy column because
--     T2.1 originally dropped the legacy `last_deploy` field
--   - apps_count: jsonb_array_length of the most recent build's apps_spec
--     (0 when no builds OR empty apps_spec) — T5.3 LIVE-bug fix; was
--     hardcoded to 0 on the list because legacy `apps[]` was dropped
--   - latest_framework_raw: first app's `type` field from the latest build's
--     apps_spec (empty string fallback) — closest semantic to the legacy
--     `framework` indicator. loopzero.yaml apps schema has `type` (server/
--     static/worker/etc.), not `framework`; the dashboard renders as a
--     Badge so the type string is the canonical "what is this app" label
--   - active_release_status_raw: status of the release that decides the
--     project's status — ACTIVE first, then in flight, then a release-level
--     failure (see the active_release LATERAL below).
--     Sponsor LIVE-caught 2026-06-18: the dashboard's /projects status
--     column was misreporting "Failed" for projects whose latest build
--     was cancelled but whose earlier release was still ACTIVE serving
--     production. The aggregate status MUST consider release state, not
--     just latest build. Caller now calls
--     api/internal/projectstatus.MapProjectStatus(active_release_status_raw,
--     last_deploy_status_raw) which prefers the release-state SoT and
--     falls back to the build state only when no release is consultable.
-- Per plan 2026-06-08-dashboard-screens-review-fixes T2.1 + ADR D2 +
-- EC-1/EC-8 absorptions, extended 2026-06-08 for T5.3 sponsor walkthrough
-- LIVE-bug, extended 2026-06-18 for the release-aware aggregate. Join
-- keys match the "project_id stores slug, not UUID" convention
-- (CLAUDE.md "Common Mistakes → Project name vs project ID"): both
-- builds.project_id and environment_targets.project_id are the project
-- name slug, joined against projects.name. Only projects.id is UUID.
SELECT
  p.id,
  p.name,
  p.tenant_id,
  p.created_by,
  p.created_at,
  COALESCE(env_count.cnt, 0)::bigint AS environment_count,
  -- Red Team loop-console#41 absorption (2026-06-27): the legacy
  -- `environment_count` collapses preview + production envs into one
  -- count. The dashboard's "Live envs" label was misleading — a project
  -- with preview-only deploys still rendered `Live envs: 1` AND
  -- `URL PENDING` side by side. Splitting the count surfaces the
  -- canonical truth: how many PRODUCTION environments are wired vs
  -- how many PREVIEW environments exist as separate fields.
  COALESCE(prod_env_count.cnt, 0)::bigint AS production_env_count,
  -- Red Team loop-console#134 absorption (2026-07-02): the dashboard
  -- "LIVE ENVS" counter must reflect the number of envs CURRENTLY
  -- SERVING (a live URL). The legacy `production_env_count` counts
  -- ALL kind='permanent' envs regardless of release state; it says 0
  -- for preview-only projects — which is the RIGHT answer for the
  -- `isPreviewOnly` heuristic, but the WRONG answer for "how many
  -- live envs does this project have right now?".
  --
  -- `active_env_count` counts every env_target (preview OR permanent)
  -- that has a corresponding release row with status='ACTIVE' for the
  -- (tenant, project, environment) tuple. Matches the truth the dashboard
  -- surfaces on the SAME PAGE (Live URL hero + Visit button when a
  -- preview env is serving). Red Team caught a preview deploy ACTIVE
  -- with Live URL 200 rendering `LIVE ENVS: 0` — counter contradicted
  -- the Live URL exposed next to it.
  COALESCE(active_env_count.cnt, 0)::bigint AS active_env_count,
  COALESCE(latest_build.status, '')::text AS last_deploy_status_raw,
  latest_build.created_at AS last_deploy_at,
  COALESCE(jsonb_array_length(latest_build.apps_spec), 0)::bigint AS apps_count,
  COALESCE(latest_build.apps_spec->0->>'type', '')::text AS latest_framework_raw,
  COALESCE(latest_build.environment, '')::text AS latest_build_environment,
  COALESCE(active_release.status, '')::text AS active_release_status_raw,
  -- T3.1 of plan dashboard-badge-data-plane-poller — closes Red Team
  -- loop-console#128. Surfaces the most recent data-plane readiness
  -- snapshot persisted by the api's readiness poller
  -- (environments.ReadinessPoller) into the dashboard /projects list so the badge
  -- can distinguish control-plane ACTIVE + data-plane-serving from
  -- control-plane ACTIVE + data-plane-down. Prefers `kind='permanent'`
  -- env_targets (production-flavor) because the badge on the list is
  -- a per-project verdict, not per-env. Rows without a snapshot yet
  -- (Cleanroom warm-up window before the first poller tick) surface
  -- as NULL — the dashboard maps NULL to the honest "Unknown" state.
  replicas_snap.last_replicas_ready_value AS last_replicas_ready_value,
  replicas_snap.last_replicas_ready_at AS last_replicas_ready_at
FROM projects p
LEFT JOIN LATERAL (
  SELECT COUNT(*) AS cnt
  FROM environment_targets et
  WHERE et.tenant_id = p.tenant_id AND et.project_id = p.name
) env_count ON true
LEFT JOIN LATERAL (
  -- Red Team loop-console#41 absorption (2026-06-27): production-only
  -- env count. A `kind = 'permanent'` env_target is a production-like
  -- (non-preview) env; a project with zero permanent envs is by
  -- definition preview-only at the env_targets layer. Combined with
  -- the latest_build_environment + active_release_status signals in
  -- projectstatus.MapProjectStatus, this is the canonical disambiguator
  -- the dashboard's "Live envs" / "URL hero" pair was missing.
  SELECT COUNT(*) AS cnt
  FROM environment_targets et
  WHERE et.tenant_id = p.tenant_id
    AND et.project_id = p.name
    AND et.kind = 'permanent'
) prod_env_count ON true
LEFT JOIN LATERAL (
  -- Red Team loop-console#134 absorption (2026-07-02): count env_targets
  -- with a currently-serving ACTIVE release. The releases table is
  -- the SoT for "is env X currently live?" — matches the SAME predicate
  -- the aggregate status mapper uses (r.status='ACTIVE' is the live band).
  -- Preview envs qualify: an env_target with kind='preview' + an ACTIVE
  -- release row means the preview is serving on a Live URL (loopzerokit
  -- preview canonical shape). Excludes ROLLING_BACK / FAILED to match
  -- what "LIVE" means to the user (fully-serving, not in-flight-failure).
  SELECT COUNT(*) AS cnt
  FROM environment_targets et
  WHERE et.tenant_id = p.tenant_id
    AND et.project_id = p.name
    AND EXISTS (
      SELECT 1 FROM releases r
      WHERE r.tenant_id = et.tenant_id
        AND r.project_id = et.project_id
        AND r.environment = et.environment
        AND r.status = 'ACTIVE'
    )
) active_env_count ON true
LEFT JOIN LATERAL (
  SELECT b.status, b.created_at, b.apps_spec, b.environment
  FROM builds b
  -- project_ref, not the name: a deleted project of the same name left its
  -- builds behind (#908).
  WHERE b.tenant_id = p.tenant_id AND b.project_ref = p.id
  ORDER BY b.created_at DESC, b.id DESC
  LIMIT 1
) latest_build ON true
LEFT JOIN LATERAL (
  -- Pick the most recent non-terminal release. The release-state SoT
  -- prefers ACTIVE (currently serving) > in flight (ROLLING_BACK, READY,
  -- PENDING) > release-level failure (ROLLBACK_FAILED, SYNC_FAILED,
  -- GIT_MIRROR_FAILED, DRIFT_ALERT), newest first within a rank. Historical
  -- states (SUPERSEDED, ROLLED_BACK, CANCELLED, ARCHIVED) are excluded so the
  -- mapper falls back to the latest build instead of attributing a stale
  -- release to the current truth. Sponsor LIVE-caught 2026-06-18
  -- (loopzerokit-example). The status set is the one
  -- api/internal/projectstatus.MapProjectStatus decides on.
  SELECT r.status
  FROM releases r
  WHERE r.tenant_id = p.tenant_id AND r.project_id = p.name
    AND r.status IN ('ACTIVE', 'ROLLING_BACK', 'READY', 'PENDING',
                     'ROLLBACK_FAILED', 'SYNC_FAILED', 'GIT_MIRROR_FAILED', 'DRIFT_ALERT')
  ORDER BY CASE r.status
             WHEN 'ACTIVE' THEN 0
             WHEN 'ROLLING_BACK' THEN 1
             WHEN 'READY' THEN 1
             WHEN 'PENDING' THEN 1
             ELSE 2
           END,
           r.created_at DESC, r.id DESC
  LIMIT 1
) active_release ON true
LEFT JOIN LATERAL (
  -- T3.1 data-plane snapshot LATERAL — companion to migration 000045.
  -- Picks the most recently scraped snapshot for a permanent env; the
  -- partial index `idx_environment_targets_last_replicas_ready_at`
  -- (WHERE NOT NULL) keeps this ordered scan cheap even during
  -- Cleanroom warm-up when most rows are still NULL.
  SELECT et.last_replicas_ready_value, et.last_replicas_ready_at
  FROM environment_targets et
  WHERE et.tenant_id = p.tenant_id
    AND et.project_id = p.name
    AND et.kind = 'permanent'
    AND et.last_replicas_ready_at IS NOT NULL
  ORDER BY et.last_replicas_ready_at DESC
  LIMIT 1
) replicas_snap ON true
WHERE p.tenant_id = $1
ORDER BY p.name;

-- name: DeleteProjectByID :execrows
-- Tenant-scoped delete. Wrapper maps 0 rows-affected → "project not
-- found" error (legacy contract).
DELETE FROM projects
WHERE tenant_id = $1 AND id = $2;
