-- queries/delivery_activation.sql: what a delivery deploy's activation does besides ending
-- its operation (#1664), and what a failure on the progress deadline does (#1630). The
-- decision worker runs the first four in the transaction of the decision; the effects
-- consumer runs the last two.

-- tenantpredicate:exempt
-- name: DeliveredDeployRelease :one
-- Worker pool, across tenants: the release a deploy names, read in the transaction of the
-- decision that activated it, when the end of the operation made it ACTIVE. No row for an
-- operation of another kind (only a deploy moves its release) nor for a release the end left
-- as it was: one its project's deletion cancelled is not announced.
SELECT r.*
FROM delivery_operations o
JOIN releases r ON r.id = o.release_id AND r.tenant_id = o.tenant_id
WHERE o.environment_uid = @environment_uid::uuid AND o.operation_id = @operation_id::uuid
  AND o.operation_kind = 'deploy' AND r.status = 'ACTIVE';

-- name: DeliveredRollbackRelease :one
-- Worker pool, across tenants: the release a rollback brought back, read in the transaction of
-- the decision that activated it, when the end of the operation made it ACTIVE (migration
-- 000123), with who asked for the rollback and its correlation. No row for an operation of
-- another kind nor for a target the end left as it was.
SELECT r.tenant_id, r.project_id, r.environment, r.id AS release_id, b.created_by, b.correlation_id
FROM delivery_operations o
JOIN releases r ON r.id = o.release_id AND r.tenant_id = o.tenant_id
JOIN rollbacks b ON b.operation_id = o.operation_id AND b.tenant_id = o.tenant_id
WHERE o.environment_uid = @environment_uid::uuid AND o.operation_id = @operation_id::uuid
  AND o.operation_kind = 'rollback' AND r.status = 'ACTIVE';

-- tenantpredicate:exempt
-- name: FailedDeployRelease :one
-- Worker pool, across tenants: the release a deploy names, read in the transaction of the
-- decision that failed it on its progress deadline, when the end of the operation left it
-- SYNC_FAILED. No row for an operation of another kind nor for a release the end did not move.
SELECT r.*
FROM delivery_operations o
JOIN releases r ON r.id = o.release_id AND r.tenant_id = o.tenant_id
WHERE o.environment_uid = @environment_uid::uuid AND o.operation_id = @operation_id::uuid
  AND o.operation_kind = 'deploy' AND r.status = 'SYNC_FAILED';

-- name: SetDeliveredEnvironmentTarget :exec
-- The environment target follows a delivery deploy's activation: the release is the one
-- asked for and the one that runs. A newer deploy that waits behind it is a pending operation
-- of the environment, not a desired release of the target. @kind is the target's when it is
-- created, and a target keeps its kind.
INSERT INTO environment_targets (
  tenant_id, project_id, environment, kind, desired_release_id, active_release_id, updated_by, correlation_id
) VALUES (
  @tenant_id, @project_id, @environment, @kind, @release_id, @release_id, @updated_by, @correlation_id
)
ON CONFLICT (tenant_id, project_id, environment)
DO UPDATE SET desired_release_id = EXCLUDED.desired_release_id, active_release_id = EXCLUDED.active_release_id,
  updated_by = EXCLUDED.updated_by, correlation_id = EXCLUDED.correlation_id, updated_at = NOW();

-- name: RecordDeliveryActivationEffects :exec
-- The activation's effects outside the transaction, for the consumer. Raises LD038 for an
-- operation that is no deploy that succeeded.
INSERT INTO delivery_activation_effects (
  environment_uid, operation_id, tenant_id, project_id, environment, release_id, build_id,
  duration_seconds, release_created_at
) VALUES (
  @environment_uid::uuid, @operation_id::uuid, @tenant_id, @project_id, @environment, @release_id, @build_id,
  @duration_seconds, @release_created_at
);

-- tenantpredicate:exempt
-- name: ClaimDeliveryActivationEffects :many
-- Worker pool, across tenants: claims the oldest activations whose effects have not run and
-- that no consumer holds, for @lease_seconds. A row another consumer holds, by its lease or by
-- a claim that has not committed yet, is skipped. The candidates are MATERIALIZED, so they are
-- chosen once: a subquery the planner put on the inner side of a nested loop would run again
-- for each row and claim more than @batch.
WITH c AS MATERIALIZED (
  SELECT f.environment_uid, f.operation_id
  FROM delivery_activation_effects f
  WHERE f.claimed_until IS NULL OR f.claimed_until <= clock_timestamp()
  ORDER BY f.activated_at, f.environment_uid, f.operation_id
  LIMIT @batch
  FOR UPDATE SKIP LOCKED
)
UPDATE delivery_activation_effects e
SET claimed_until = clock_timestamp() + make_interval(secs => @lease_seconds::float8)
FROM c
WHERE e.environment_uid = c.environment_uid AND e.operation_id = c.operation_id
RETURNING e.environment_uid, e.operation_id, e.tenant_id, e.project_id, e.environment,
  e.release_id, e.build_id, e.duration_seconds, e.release_created_at, e.activated_at,
  e.claimed_until;

-- tenantpredicate:exempt
-- name: DeleteDeliveryActivationEffects :execrows
-- The activation's effects ran under the claim that ends at @claimed_until. No row when the
-- lease ended and another consumer claimed it since: that one runs the effects again.
DELETE FROM delivery_activation_effects
WHERE environment_uid = @environment_uid::uuid AND operation_id = @operation_id::uuid
  AND claimed_until = @claimed_until::timestamptz;
