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
-- Whether the repository's project (its project id, the column project_name) exists in the
-- tenant: then it is not deleted, whatever queued it.
SELECT EXISTS (
    SELECT 1 FROM projects p
    WHERE p.tenant_id = @tenant_id AND p.id = @project_ref::text
)::boolean AS in_use;

-- tenantpredicate:exempt
-- name: LiveProjectRefs :many
-- Cross-tenant pool: the registry sweep. Which of the project ids it found in the registry
-- name a project that exists, or one whose deletion is running (that deletion deletes its
-- repositories itself). Project ids are unique across tenants.
SELECT p.id::text AS project_ref FROM projects p WHERE p.id = ANY(@project_refs::text[])
UNION
SELECT d.project_id::text FROM project_deletions d
WHERE d.project_id = ANY(@project_refs::text[]) AND d.state = 'deleting';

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
