-- queries/project_deletions.sql: project deletion operations (migration 000088, #1011) and
-- the tenant image repositories they leave (#1018).

-- name: RequestProjectDeletion :one
-- Request pool, tenant scoped. Starts the deletion, or returns the one already running for
-- the same project and environment: a repeated DELETE answers with the same operation.
INSERT INTO project_deletions (tenant_id, project_id, project_name, environment, environments, requested_by, correlation_id)
VALUES (@tenant_id, @project_id, @project_name, @environment, @environments::text[], @requested_by, @correlation_id)
ON CONFLICT (tenant_id, project_id, environment) WHERE state = 'deleting'
DO UPDATE SET updated_at = project_deletions.updated_at
RETURNING *;

-- name: GetProjectDeletion :one
SELECT * FROM project_deletions
WHERE tenant_id = @tenant_id AND id = @id;

-- name: ListActiveProjectDeletions :many
-- The operations still running in the tenant, for its project list.
SELECT * FROM project_deletions
WHERE tenant_id = @tenant_id AND state = 'deleting'
ORDER BY requested_at;

-- name: ActiveProjectDeletionFor :one
-- The running deletion that covers a project's environment: one of the whole project, or of
-- that environment. An empty environment matches any running deletion of the project.
SELECT * FROM project_deletions
WHERE tenant_id = @tenant_id AND project_name = @project_name AND state = 'deleting'
  AND (environment = '' OR @environment::text = '' OR environment = @environment::text)
ORDER BY requested_at
LIMIT 1;

-- tenantpredicate:exempt
-- name: ClaimDueProjectDeletions :many
-- Cross-tenant pool: the deletion worker on the leader. Takes the due operations no other
-- worker holds, holds them for the lease and counts the attempt. tenant_id is returned and
-- every later statement names it.
UPDATE project_deletions
SET lease_until = now() + make_interval(secs => @lease_seconds::double precision),
    attempts = attempts + 1,
    updated_at = now()
WHERE id IN (
    SELECT d.id FROM project_deletions d
    WHERE d.state = 'deleting' AND d.next_attempt_at <= now()
      AND (d.lease_until IS NULL OR d.lease_until < now())
    ORDER BY d.next_attempt_at
    LIMIT @batch
    FOR UPDATE SKIP LOCKED
)
RETURNING *;

-- name: SetProjectDeletionStep :exec
UPDATE project_deletions SET step = @step, updated_at = now()
WHERE tenant_id = @tenant_id AND id = @id AND state = 'deleting';

-- name: DeferProjectDeletion :exec
-- Records a failed attempt and when to try again, and releases the lease.
UPDATE project_deletions
SET last_error = @last_error, next_attempt_at = @next_attempt_at, lease_until = NULL, updated_at = now()
WHERE tenant_id = @tenant_id AND id = @id AND state = 'deleting';

-- name: CompleteProjectDeletion :exec
UPDATE project_deletions
SET state = 'deleted', step = 'done', last_error = '', lease_until = NULL,
    completed_at = now(), updated_at = now()
WHERE tenant_id = @tenant_id AND id = @id AND state = 'deleting';

-- tenantpredicate:exempt
-- name: CountActiveProjectDeletions :one
-- Cross-tenant pool: the gauges of the deletion worker.
SELECT count(*)::bigint AS active,
       COALESCE(EXTRACT(EPOCH FROM now() - min(requested_at)), 0)::double precision AS oldest_age_seconds
FROM project_deletions
WHERE state = 'deleting';

-- name: ProjectRegistryRepositories :many
-- Request pool, tenant scoped. The repositories under the registry prefix the project's
-- builds pushed to (<tenant>/<project>-<app>, naming.ImageTag; the apps are the build's
-- apps_spec, which a deploy records at submission), less any that a build of
-- another live project of the tenant also pushed to: "web" with app "api-x" and "web-api"
-- with app "x" share one repository, and deleting one project must not delete the other's.
SELECT DISTINCT (b.tenant_id || '/' || b.project_id || '-' || (ba.spec->>'name'))::text AS repository_path
FROM builds b
JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(b.apps_spec) = 'array' THEN b.apps_spec ELSE '[]'::jsonb END) AS ba(spec) ON ba.spec->>'name' ~ '^[a-z][a-z0-9-]{0,62}$'
WHERE b.tenant_id = @tenant_id AND b.project_id = @project_name
  AND NOT EXISTS (
    SELECT 1
    FROM builds b2
    JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(b2.apps_spec) = 'array' THEN b2.apps_spec ELSE '[]'::jsonb END) AS ba2(spec) ON ba2.spec->>'name' ~ '^[a-z][a-z0-9-]{0,62}$'
    JOIN projects p ON p.tenant_id = b2.tenant_id AND p.name = b2.project_id
    WHERE b2.tenant_id = b.tenant_id
      AND p.id <> @project_id::text
      AND b2.project_id || '-' || (ba2.spec->>'name') = b.project_id || '-' || (ba.spec->>'name')
  )
ORDER BY 1;

-- name: ProjectBuildsWithoutApps :one
-- Request pool, tenant scoped. Succeeded builds that pushed to a repository the deletion
-- cannot name: their apps_spec names no app, or names one that is not an app name
-- (validation.ValidateAppName), which the listing above leaves out. Counted for the
-- project's own builds (project_ref), and for the builds of a live project whose
-- repositories could be the same paths (one name is the other's followed by "-"), whose
-- shared repository the listing could then not hold back. Builds of a deleted project of
-- the same name do not count: that deletion is over, and its repositories are the sweep's.
SELECT count(*)::bigint AS unnamed
FROM builds b
WHERE b.tenant_id = @tenant_id AND b.status = 'SUCCEEDED'
  AND (
    b.project_ref = @project_id::text
    OR EXISTS (
      SELECT 1 FROM projects p
      WHERE p.tenant_id = b.tenant_id AND p.id = b.project_ref AND p.id <> @project_id::text
        AND (starts_with(p.name, @project_name::text || '-') OR starts_with(@project_name::text, p.name || '-'))
    )
  )
  AND (
    NOT EXISTS (
      SELECT 1
      FROM jsonb_array_elements(CASE WHEN jsonb_typeof(b.apps_spec) = 'array' THEN b.apps_spec ELSE '[]'::jsonb END) AS ba(spec)
      WHERE ba.spec->>'name' ~ '^[a-z][a-z0-9-]{0,62}$'
    )
    OR EXISTS (
      SELECT 1
      FROM jsonb_array_elements(CASE WHEN jsonb_typeof(b.apps_spec) = 'array' THEN b.apps_spec ELSE '[]'::jsonb END) AS ba(spec)
      WHERE ba.spec->>'name' IS NULL OR ba.spec->>'name' !~ '^[a-z][a-z0-9-]{0,62}$'
    )
  );

-- tenantpredicate:exempt
-- name: QueueTeamRegistryRepositories :execrows
-- Cross-tenant pool, inside a team purge, before its builds are deleted: queues every
-- repository the teams' builds pushed to. A repository already queued and not yet deleted
-- keeps its row.
INSERT INTO registry_repository_deletions (repository_path, tenant_id, project_name, reason)
SELECT DISTINCT ON (path) path, tenant_id, project_name, 'team'
FROM (
    SELECT (b.tenant_id || '/' || b.project_id || '-' || (ba.spec->>'name'))::text AS path,
           b.tenant_id, b.project_id AS project_name
    FROM builds b
    JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(b.apps_spec) = 'array' THEN b.apps_spec ELSE '[]'::jsonb END) AS ba(spec) ON ba.spec->>'name' ~ '^[a-z][a-z0-9-]{0,62}$'
    WHERE b.tenant_id = ANY(@tenant_ids::text[])
) r
ORDER BY path
ON CONFLICT (repository_path) DO UPDATE
SET reason = EXCLUDED.reason, requested_at = now(), attempts = 0, next_attempt_at = now(),
    last_error = '', deleted_at = NULL
WHERE registry_repository_deletions.deleted_at IS NOT NULL;

-- tenantpredicate:exempt
-- name: SweepDeletedProjectRepositories :many
-- Cross-tenant pool: the registry sweep. A repository whose project the database confirms
-- deleted: every build that pushed to it lost its project row (project_ref set to NULL when
-- the row was deleted), no live project's build pushed to it, no deletion of that project is
-- running, the last push is older than @settle_seconds, and it was not deleted since.
SELECT c.path::text AS repository_path, c.tenant_id, c.project_name
FROM (
    SELECT (b.tenant_id || '/' || b.project_id || '-' || (ba.spec->>'name'))::text AS path,
           b.tenant_id, b.project_id AS project_name,
           max(b.created_at) AS last_push,
           bool_and(b.project_ref IS NULL) AS project_deleted
    FROM builds b
    JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(b.apps_spec) = 'array' THEN b.apps_spec ELSE '[]'::jsonb END) AS ba(spec) ON ba.spec->>'name' ~ '^[a-z][a-z0-9-]{0,62}$'
    GROUP BY 1, 2, 3
) c
WHERE c.project_deleted
  AND c.last_push < now() - make_interval(secs => @settle_seconds::double precision)
  AND NOT EXISTS (
    SELECT 1 FROM projects p
    WHERE p.tenant_id = c.tenant_id AND p.name = c.project_name
  )
  AND NOT EXISTS (
    SELECT 1
    FROM builds b2
    JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(b2.apps_spec) = 'array' THEN b2.apps_spec ELSE '[]'::jsonb END) AS ba2(spec) ON ba2.spec->>'name' ~ '^[a-z][a-z0-9-]{0,62}$'
    JOIN projects p ON p.tenant_id = b2.tenant_id AND p.name = b2.project_id
    WHERE b2.tenant_id = c.tenant_id
      AND (b2.tenant_id || '/' || b2.project_id || '-' || (ba2.spec->>'name')) = c.path
  )
  AND NOT EXISTS (
    SELECT 1 FROM project_deletions d
    WHERE d.tenant_id = c.tenant_id AND d.project_name = c.project_name AND d.state = 'deleting'
  )
  AND NOT EXISTS (
    SELECT 1 FROM registry_repository_deletions r
    WHERE r.repository_path = c.path AND (r.deleted_at IS NULL OR r.deleted_at >= c.last_push)
  )
ORDER BY 1
LIMIT @batch;

-- tenantpredicate:exempt
-- name: QueueRegistryRepository :exec
-- Cross-tenant pool: the sweep queues one repository.
INSERT INTO registry_repository_deletions (repository_path, tenant_id, project_name, reason)
VALUES (@repository_path, @tenant_id, @project_name, @reason)
ON CONFLICT (repository_path) DO UPDATE
SET reason = EXCLUDED.reason, requested_at = now(), attempts = 0, next_attempt_at = now(),
    last_error = '', deleted_at = NULL
WHERE registry_repository_deletions.deleted_at IS NOT NULL;

-- tenantpredicate:exempt
-- name: ClaimDueRegistryRepositoryDeletions :many
-- Cross-tenant pool: the registry loop on the leader. Takes the due rows and moves their next
-- attempt past the lease, so a second loop does not take them while this one works.
UPDATE registry_repository_deletions
SET attempts = attempts + 1,
    next_attempt_at = now() + make_interval(secs => @lease_seconds::double precision)
WHERE repository_path IN (
    SELECT r.repository_path FROM registry_repository_deletions r
    WHERE r.deleted_at IS NULL AND r.next_attempt_at <= now()
    ORDER BY r.next_attempt_at
    LIMIT @batch
    FOR UPDATE SKIP LOCKED
)
RETURNING *;

-- name: RegistryRepositoryInUse :one
-- Whether a build of a live project of the tenant pushed to the repository: then it is not
-- deleted, whatever queued it.
SELECT EXISTS (
    SELECT 1
    FROM builds b
    JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(b.apps_spec) = 'array' THEN b.apps_spec ELSE '[]'::jsonb END) AS ba(spec) ON ba.spec->>'name' ~ '^[a-z][a-z0-9-]{0,62}$'
    JOIN projects p ON p.tenant_id = b.tenant_id AND p.name = b.project_id
    WHERE b.tenant_id = @tenant_id
      AND (b.tenant_id || '/' || b.project_id || '-' || (ba.spec->>'name')) = @repository_path::text
)::boolean AS in_use;

-- name: MarkRegistryRepositoryDeleted :exec
UPDATE registry_repository_deletions
SET deleted_at = now(), last_error = ''
WHERE tenant_id = @tenant_id AND repository_path = @repository_path AND deleted_at IS NULL;

-- name: DropRegistryRepositoryDeletion :exec
-- A repository a live project uses leaves the queue without being deleted.
DELETE FROM registry_repository_deletions
WHERE tenant_id = @tenant_id AND repository_path = @repository_path AND deleted_at IS NULL;

-- name: DeferRegistryRepositoryDeletion :exec
UPDATE registry_repository_deletions
SET last_error = @last_error, next_attempt_at = @next_attempt_at
WHERE tenant_id = @tenant_id AND repository_path = @repository_path AND deleted_at IS NULL;
