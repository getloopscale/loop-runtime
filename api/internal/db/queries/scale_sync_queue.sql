-- queries/scale_sync_queue.sql: the environments whose scale waits for a
-- running ArgoCD operation (migration 000079, #686).

-- name: EnqueueScaleSync :exec
-- Request pool, tenant scoped. A second scale while one waits makes the row
-- due again and starts its count over.
INSERT INTO scale_sync_queue (tenant_id, project_id, environment)
VALUES ($1, $2, $3)
ON CONFLICT (tenant_id, project_id, environment)
DO UPDATE SET requested_at = now(), attempts = 0, next_attempt_at = now(), last_error = '';

-- tenantpredicate:exempt
-- name: ListDueScaleSyncs :many
-- Cross-tenant pool: the scale sync loop on the leader. tenant_id is selected
-- and every later statement names it.
SELECT tenant_id, project_id, environment, requested_at, attempts
FROM scale_sync_queue
WHERE next_attempt_at <= now()
ORDER BY next_attempt_at
LIMIT $1;

-- name: DeleteScaleSync :exec
-- Removes the row the loop synced, unless a scale queued it again since.
DELETE FROM scale_sync_queue
WHERE tenant_id = $1 AND project_id = $2 AND environment = $3 AND requested_at = $4;

-- name: DeferScaleSync :exec
-- Records a failed try and when to try again.
UPDATE scale_sync_queue
SET attempts = attempts + 1, next_attempt_at = $5, last_error = $6
WHERE tenant_id = $1 AND project_id = $2 AND environment = $3 AND requested_at = $4;
