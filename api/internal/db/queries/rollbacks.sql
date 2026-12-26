-- queries/rollbacks.sql: the record of each rollback (migration 000070).
--
-- One row per rollback, inserted when it starts and closed once, when it ends.
-- Every query carries the tenant, in addition to row level security.

-- name: InsertRollback :exec
-- Runs on the transaction that starts the rollback (ROLLING_BACK, or its delivery operation), so a
-- rollback that started always has its record. project_ref is the project of
-- the release rolled back from (#909, migration 000086). operation_id names the delivery
-- operation of a rollback through the outbox, whose end closes the record (000123), and is
-- NULL for a rollback through GitOps.
INSERT INTO rollbacks (
  id, tenant_id, project_id, environment,
  from_release_id, from_build_id, to_release_id, to_build_id,
  created_by, correlation_id, project_ref, operation_id
) VALUES (
  $1, $2, $3, $4, $5, $6, $7, $8, $9, $10,
  (SELECT r.project_ref FROM releases r WHERE r.id = $5 AND r.tenant_id = $2),
  $11
);

-- name: FinishRollback :execrows
-- Closes a rollback that is still in progress. A second close changes nothing:
-- the first outcome recorded is the one that stands.
UPDATE rollbacks
SET status = $3, failure_reason = $4, finished_at = now()
WHERE id = $1 AND tenant_id = $2 AND status = 'IN_PROGRESS';

-- name: ListRollbacksByProject :many
-- Only the rollbacks of the project that has the name now: a deleted project's
-- rollbacks keep the name in project_id but lost their project_ref (#909).
SELECT * FROM rollbacks
WHERE rollbacks.tenant_id = sqlc.arg(tenant_id)
  AND project_ref = (SELECT p.id FROM projects p
                      WHERE p.tenant_id = sqlc.arg(tenant_id) AND p.name = sqlc.arg(project_id))
ORDER BY created_at DESC
LIMIT sqlc.arg('limit');

-- name: LastRollbackTo :one
-- When the last rollback that ended on this release finished, which is when
-- the release became active again. NULL when no rollback ended on it.
SELECT max(finished_at)::timestamptz AS finished_at
FROM rollbacks
WHERE tenant_id = $1 AND to_release_id = $2 AND status = 'SUCCEEDED';
