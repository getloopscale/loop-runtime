-- queries/delivery_acknowledgements.sql: acknowledgements and statuses of the delivery
-- outbox (migration 000093, #1094). Every statement runs on the worker pool that serves the
-- cells' agents, across tenants, bound to the cell the agent authenticated as.

-- tenantpredicate:exempt
-- name: LockDeliveryCommandOfCell :one
-- Holds the command for the acknowledgement or rebinding that follows in the transaction.
SELECT * FROM delivery_commands
WHERE id = @id AND cell_id = @cell_id
FOR UPDATE;

-- tenantpredicate:exempt
-- name: LockDeliveryCellState :one
SELECT * FROM delivery_cell_states
WHERE environment_uid = @environment_uid AND cell_id = @cell_id
FOR UPDATE;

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
    @acked_epoch, @acked_revision, @now, @now);

-- tenantpredicate:exempt
-- name: AdvanceDeliveryAckedKey :exec
UPDATE delivery_cell_states
SET acked_epoch = @acked_epoch, acked_revision = @acked_revision, updated_at = @now
WHERE environment_uid = @environment_uid AND cell_id = @cell_id AND bound_uid = @bound_uid
  AND (acked_epoch, acked_revision) < (@acked_epoch::bigint, @acked_revision::bigint);

-- tenantpredicate:exempt
-- name: AcknowledgeDeliveryCommand :execrows
UPDATE delivery_commands
SET state = 'acknowledged', acked_resource_uid = @resource_uid, acked_generation = @generation,
    completed_at = @now, updated_at = @now
WHERE id = @id AND cell_id = @cell_id AND state = 'pending' AND claim_id = @claim_id;

-- tenantpredicate:exempt
-- name: BlockDeliveryCommand :execrows
-- The cell holds other manifests under the command's key: nothing delivers it again.
UPDATE delivery_commands
SET state = 'blocked', last_error = @last_error, completed_at = @now, updated_at = @now
WHERE id = @id AND cell_id = @cell_id AND state = 'pending' AND claim_id = @claim_id;

-- tenantpredicate:exempt
-- name: RetireDeliveryUID :exec
INSERT INTO delivery_retired_uids (environment_uid, cell_id, tenant_id, resource_uid, retired_at)
VALUES (@environment_uid, @cell_id, @tenant_id, @resource_uid, @now);

-- tenantpredicate:exempt
-- name: RebindDeliveryCellState :execrows
-- Binds the new UID in place of the one the agent showed gone, and forgets the status taken
-- from the old one. The accepted sequence stays.
UPDATE delivery_cell_states
SET bound_uid = @new_uid, status_uid = NULL, status_epoch = NULL, status_revision = NULL,
    status_generation = NULL, status_observed_generation = NULL, status_ready = false,
    status_digest = NULL, status_received_at = NULL, bound_at = @now, updated_at = @now
WHERE environment_uid = @environment_uid AND cell_id = @cell_id AND bound_uid = @old_uid;

-- tenantpredicate:exempt
-- name: AcceptDeliveryStatus :execrows
-- A status is accepted only from the bound UID, for the acknowledged epoch, for a key the
-- cell acknowledged, and with a sequence above the last one accepted.
UPDATE delivery_cell_states
SET accepted_seq = @seq, status_uid = @resource_uid, status_epoch = @epoch,
    status_revision = @revision, status_generation = @generation,
    status_observed_generation = @observed_generation, status_ready = @ready,
    status_digest = @snapshot_digest, status_received_at = @now, updated_at = @now
WHERE environment_uid = @environment_uid AND cell_id = @cell_id
  AND bound_uid = @resource_uid
  AND accepted_seq < @seq
  AND acked_epoch = @epoch
  AND (@epoch::bigint, @revision::bigint) <= (acked_epoch, acked_revision);

-- tenantpredicate:exempt
-- name: DeliveryCellState :one
SELECT * FROM delivery_cell_states
WHERE environment_uid = @environment_uid AND cell_id = @cell_id;
