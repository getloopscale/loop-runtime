-- queries/artifacts.sql: shared artifacts and their invites (migration 000072).
--
-- Every query carries the tenant, in addition to row level security, except
-- the two that open an artifact shared across tenants. Those run on the worker
-- pool, under the read-only cross-tenant policy of 000072.

-- name: InsertArtifact :exec
INSERT INTO artifacts (
  id, tenant_id, author_id, author_email, title, visibility, version, size_bytes, file_count
) VALUES (
  $1, $2, $3, $4, $5, $6, $7, $8, $9
);

-- name: GetArtifact :one
SELECT * FROM artifacts WHERE tenant_id = $1 AND id = $2;

-- name: ListArtifactsByAuthor :many
SELECT * FROM artifacts
WHERE tenant_id = $1 AND author_id = $2
ORDER BY updated_at DESC, id;

-- name: SetArtifactVersion :execrows
-- Moves the artifact to the next version only from the one the publish started
-- from; zero rows means another publish got there first.
UPDATE artifacts
SET version = $4, size_bytes = $5, file_count = $6, updated_at = now()
WHERE tenant_id = $1 AND id = $2 AND version = $3;

-- name: UpdateArtifact :execrows
UPDATE artifacts
SET title = $3, visibility = $4, updated_at = now()
WHERE tenant_id = $1 AND id = $2;

-- name: TouchArtifact :execrows
UPDATE artifacts SET updated_at = now() WHERE tenant_id = $1 AND id = $2;

-- name: DeleteArtifact :execrows
DELETE FROM artifacts WHERE tenant_id = $1 AND id = $2;

-- name: CountArtifactsByTenant :one
SELECT count(*)::int AS artifacts FROM artifacts WHERE tenant_id = $1;

-- name: ListArtifactInvites :many
SELECT email FROM artifact_invites
WHERE tenant_id = $1 AND artifact_id = $2
ORDER BY email;

-- name: DeleteArtifactInvites :exec
DELETE FROM artifact_invites WHERE tenant_id = $1 AND artifact_id = $2;

-- name: InsertArtifactInvite :exec
INSERT INTO artifact_invites (artifact_id, tenant_id, email) VALUES ($1, $2, $3);

-- tenantpredicate:exempt
-- name: FindArtifactAcrossTenants :one
-- Opens an artifact by id for someone who may sit in another tenant. Runs on the
-- worker pool; the handler decides from the row whether the caller may see it.
SELECT * FROM artifacts WHERE id = $1;

-- tenantpredicate:exempt
-- name: ListArtifactInvitesAcrossTenants :many
SELECT email FROM artifact_invites WHERE artifact_id = $1 ORDER BY email;
