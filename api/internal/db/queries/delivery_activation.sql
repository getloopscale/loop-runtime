-- queries/delivery_activation.sql: what a delivery deploy's activation does besides ending
-- its operation (#1664). The decision worker runs the first three in the transaction of the
-- decision; the effects consumer runs the last two.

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
-- name: TakeDeliveryActivationEffects :many
-- Worker pool, across tenants: the oldest activations whose effects have not run, locked
-- until the consumer's transaction ends. A row another consumer holds is skipped.
SELECT environment_uid, operation_id, tenant_id, project_id, environment, release_id, build_id,
  duration_seconds, release_created_at, activated_at
FROM delivery_activation_effects
ORDER BY activated_at, environment_uid, operation_id
LIMIT @batch
FOR UPDATE SKIP LOCKED;

-- tenantpredicate:exempt
-- name: DeleteDeliveryActivationEffects :execrows
-- The activation's effects ran.
DELETE FROM delivery_activation_effects
WHERE environment_uid = @environment_uid::uuid AND operation_id = @operation_id::uuid;
