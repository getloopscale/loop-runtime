-- queries/reports.sql: shared reports and their invites (migration 000072).
--
-- Every query carries the tenant, in addition to row level security, except
-- the two that open a report shared across tenants. Those run on the worker
-- pool, under the read-only cross-tenant policy of 000072.

-- name: InsertReport :exec
INSERT INTO reports (
  id, tenant_id, author_id, author_email, title, visibility, version, size_bytes, file_count
) VALUES (
  $1, $2, $3, $4, $5, $6, $7, $8, $9
);

-- name: GetReport :one
SELECT * FROM reports WHERE tenant_id = $1 AND id = $2;

-- name: ListReportsByAuthor :many
SELECT * FROM reports
WHERE tenant_id = $1 AND author_id = $2
ORDER BY updated_at DESC, id;

-- name: SetReportVersion :execrows
-- Moves the report to the next version only from the one the publish started
-- from; zero rows means another publish got there first.
UPDATE reports
SET version = $4, size_bytes = $5, file_count = $6, updated_at = now()
WHERE tenant_id = $1 AND id = $2 AND version = $3;

-- name: UpdateReport :execrows
UPDATE reports
SET title = $3, visibility = $4, updated_at = now()
WHERE tenant_id = $1 AND id = $2;

-- name: TouchReport :execrows
UPDATE reports SET updated_at = now() WHERE tenant_id = $1 AND id = $2;

-- name: DeleteReport :execrows
DELETE FROM reports WHERE tenant_id = $1 AND id = $2;

-- name: CountReportsByTenant :one
SELECT count(*)::int AS reports FROM reports WHERE tenant_id = $1;

-- name: ListReportInvites :many
SELECT email FROM report_invites
WHERE tenant_id = $1 AND report_id = $2
ORDER BY email;

-- name: DeleteReportInvites :exec
DELETE FROM report_invites WHERE tenant_id = $1 AND report_id = $2;

-- name: InsertReportInvite :exec
INSERT INTO report_invites (report_id, tenant_id, email) VALUES ($1, $2, $3);

-- tenantpredicate:exempt
-- name: FindReportAcrossTenants :one
-- Opens a report by id for someone who may sit in another tenant. Runs on the
-- worker pool; the handler decides from the row whether the caller may see it.
SELECT * FROM reports WHERE id = $1;

-- tenantpredicate:exempt
-- name: ListReportInvitesAcrossTenants :many
SELECT email FROM report_invites WHERE report_id = $1 ORDER BY email;
