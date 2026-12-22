-- queries/delivery_acknowledgements.sql: acknowledgements and statuses of the delivery
-- outbox (migration 000093, #1094). The writes run on the worker pool that serves the cells'
-- agents, across tenants, bound to the cell the agent authenticated as, after
-- LockDeliveryCommandOfCell or LockDeliveryCellState in the same transaction.

-- tenantpredicate:exempt
-- name: DeliveryClaimIsCurrent :one
-- Read after LockDeliveryCommandOfCell: whether the claim is the command's and unexpired on
-- the database's clock, with the row held.
SELECT COALESCE(claim_id = @claim_id AND claim_expires_at > clock_timestamp(), false)::boolean AS current
FROM delivery_commands
WHERE id = @id;

-- tenantpredicate:exempt
-- name: DeliveryUIDRetired :one
SELECT EXISTS (
    SELECT 1 FROM delivery_retired_uids
    WHERE environment_uid = @environment_uid AND cell_id = @cell_id AND resource_uid = @resource_uid
) AS retired;

-- tenantpredicate:exempt
-- name: BindDeliveryCellState :exec
-- The first acknowledgement of the environment in the cell binds the UID it read back.
INSERT INTO delivery_cell_states (environment_uid, cell_id, tenant_id, bound_uid,
    acked_epoch, acked_revision, bound_at, updated_at)
VALUES (@environment_uid, @cell_id, @tenant_id, @bound_uid,
    @acked_epoch, @acked_revision, clock_timestamp(), clock_timestamp());

-- tenantpredicate:exempt
-- name: RetireDeliveryUID :exec
INSERT INTO delivery_retired_uids (environment_uid, cell_id, tenant_id, resource_uid)
VALUES (@environment_uid, @cell_id, @tenant_id, @resource_uid);

-- tenantpredicate:exempt
-- name: RebindDeliveryCellState :execrows
-- Binds the new UID in place of the one the agent showed gone, and forgets the status taken
-- from the old one. The accepted sequence stays. Runs under the lock of the environment's
-- one pending command in the cell, which serializes every binding of the pair.
UPDATE delivery_cell_states
SET bound_uid = @new_uid, status_uid = NULL, status_epoch = NULL, status_revision = NULL,
    status_generation = NULL, status_observed_generation = NULL, status_ready = false,
    status_digest = NULL, status_received_at = NULL,
    bound_at = clock_timestamp(), updated_at = clock_timestamp()
WHERE environment_uid = @environment_uid AND cell_id = @cell_id;

-- tenantpredicate:exempt
-- name: AdvanceDeliveryAckedKey :exec
-- The key of the command just acknowledged. It only grows: only the newest command of the
-- environment and cell is pending, and a newer revision supersedes it.
UPDATE delivery_cell_states
SET acked_epoch = @acked_epoch, acked_revision = @acked_revision, updated_at = clock_timestamp()
WHERE environment_uid = @environment_uid AND cell_id = @cell_id;

-- tenantpredicate:exempt
-- name: AcknowledgeDeliveryCommand :execrows
-- The claim stays on the acknowledged command, so the same reply sent again is recognised.
UPDATE delivery_commands
SET state = 'acknowledged', acked_resource_uid = @resource_uid, acked_generation = @generation,
    completed_at = clock_timestamp(), updated_at = clock_timestamp()
WHERE id = @id AND state = 'pending' AND claim_id = @claim_id;

-- tenantpredicate:exempt
-- name: BlockDeliveryCommand :execrows
-- The cell holds other manifests under the command's key: nothing delivers it again.
UPDATE delivery_commands
SET state = 'blocked', last_error = @last_error, completed_at = clock_timestamp(),
    updated_at = clock_timestamp()
WHERE id = @id AND state = 'pending' AND claim_id = @claim_id;

-- tenantpredicate:exempt
-- name: AcceptDeliveryStatus :execrows
-- A status is accepted only from the bound UID, for the acknowledged epoch, for a key the
-- cell acknowledged, and with a sequence above the last one accepted.
UPDATE delivery_cell_states
SET accepted_seq = @seq::bigint, status_uid = @resource_uid::text, status_epoch = @epoch::bigint,
    status_revision = @revision::bigint, status_generation = @generation::bigint,
    status_observed_generation = @observed_generation::bigint, status_ready = @ready::boolean,
    status_digest = @snapshot_digest::text, status_received_at = clock_timestamp(),
    updated_at = clock_timestamp()
WHERE environment_uid = @environment_uid AND cell_id = @cell_id
  AND bound_uid = @resource_uid::text
  AND accepted_seq < @seq::bigint
  AND acked_epoch = @epoch::bigint
  AND acked_revision >= @revision::bigint;

-- tenantpredicate:exempt
-- name: DeliveryCellStateOfCell :one
-- Worker pool: the binding an acknowledgement checks, under the lock of the environment's
-- one pending command in the cell, and why a status was not accepted.
SELECT * FROM delivery_cell_states
WHERE environment_uid = @environment_uid AND cell_id = @cell_id;

-- name: DeliveryCellStatesOfEnvironment :many
-- Request pool: what each cell acknowledged and last reported for the environment.
SELECT * FROM delivery_cell_states
WHERE tenant_id = @tenant_id AND environment_uid = @environment_uid
ORDER BY cell_id;
