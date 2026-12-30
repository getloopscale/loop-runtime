-- queries/delivery_deletions.sql: the deletion of an environment through the delivery
-- outbox (migration delivery_environment_deletion, #1247). The writes are calls to the migration's functions.

-- name: RecordDeliveryDeletion :one
-- Records the environment's deletion, or returns the one recorded. Raises LD001, LD002,
-- LD006 or LD020.
SELECT r.replayed::boolean AS replayed, r.environment_uid::uuid AS environment_uid,
    r.revision::bigint AS revision, r.placement_epoch::bigint AS placement_epoch,
    r.operation_id::uuid AS operation_id, r.completed::boolean AS completed
FROM delivery_record_deletion(@tenant_id::text, @environment_uid::uuid, @operation_id::uuid,
    @request_digest::text)
    AS r(replayed, environment_uid, revision, placement_epoch, operation_id, completed);

-- tenantpredicate:exempt
-- name: ConfirmDeliveryRetirement :one
-- The cell is named by its certificate; the function checks the command is of that cell.
SELECT delivery_confirm_retirement(@cell_id::text, @id::uuid, @claim_id::uuid)::text AS outcome;

-- name: DeliveryDeletionCells :many
SELECT * FROM delivery_deletion_cells
WHERE tenant_id = @tenant_id AND environment_uid = @environment_uid
ORDER BY cell_id;
