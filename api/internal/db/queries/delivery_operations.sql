-- queries/delivery_operations.sql: the operations of the delivery path (migration 000106,
-- §3.1 of the operator plan). Every write is a call to one of the migration's functions.

-- name: BeginDeliveryOperation :one
-- Records the operation's revision and the operation, or returns the revision the operation
-- already recorded. Raises LD001, LD002, LD003, LD005 or LD006.
SELECT r.replayed::boolean AS replayed, r.environment_uid::uuid AS environment_uid,
    r.revision::bigint AS revision, r.placement_epoch::bigint AS placement_epoch, r.cell_id::text AS cell_id,
    r.operation_id::uuid AS operation_id, r.operation_kind::text AS operation_kind,
    r.request_digest::text AS request_digest, r.snapshot_digest::text AS snapshot_digest
FROM delivery_begin_operation(@tenant_id::text, @environment_uid::uuid, @operation_id::uuid,
    @operation_kind::text, @request_digest::text, @snapshot::bytea, @release_id::text,
    sqlc.narg(source_environment_uid)::uuid, @correlation_id::text)
    AS r(replayed, environment_uid, revision, placement_epoch, cell_id, operation_id, operation_kind,
         request_digest, snapshot_digest);

-- name: DeliveryOperationsOfEnvironment :many
SELECT * FROM delivery_operations
WHERE tenant_id = @tenant_id AND environment_uid = @environment_uid
ORDER BY revision;
