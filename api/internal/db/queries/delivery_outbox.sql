-- queries/delivery_outbox.sql: the delivery outbox (migration 000092, #1094). Every write
-- is a call to one of the migration's functions, which hold the rules of each transition;
-- the serving roles may only read the tables.

-- name: RegisterDeliveryEnvironment :one
-- Gives the environment its UUID, or returns the live one with the same name.
SELECT * FROM delivery_register_environment(@tenant_id::text, @project_id::text, @environment::text, @cell_id::text);

-- name: RecordDeliveryRevision :one
-- Records the next revision and its command, or returns the revision the operation
-- already recorded. Raises LD001, LD002, LD003 or LD005.
SELECT r.replayed::boolean AS replayed, r.environment_uid::uuid AS environment_uid,
    r.revision::bigint AS revision, r.placement_epoch::bigint AS placement_epoch, r.cell_id::text AS cell_id,
    r.operation_id::uuid AS operation_id, r.operation_kind::text AS operation_kind,
    r.request_digest::text AS request_digest, r.snapshot_digest::text AS snapshot_digest
FROM delivery_record_revision(@tenant_id::text, @environment_uid::uuid, @operation_id::uuid,
    @operation_kind::text, @request_digest::text, @snapshot::bytea)
    AS r(replayed, environment_uid, revision, placement_epoch, cell_id, operation_id, operation_kind,
         request_digest, snapshot_digest);

-- name: SettleDeliveryOperation :exec
-- Raises LD004 when the operation is not the one in flight.
SELECT delivery_settle_operation(@tenant_id::text, @environment_uid::uuid, @operation_id::uuid);

-- name: DeliveryCommandsOfEnvironment :many
SELECT * FROM delivery_commands
WHERE tenant_id = @tenant_id AND environment_uid = @environment_uid
ORDER BY placement_epoch, revision, cell_id, kind;

-- tenantpredicate:exempt
-- name: ClaimDeliveryCommands :many
-- Worker pool, across tenants, bound to one cell.
SELECT c.id::uuid AS id, c.tenant_id::text AS tenant_id, c.environment_uid::uuid AS environment_uid,
    c.cell_id::text AS cell_id, c.placement_epoch::bigint AS placement_epoch, c.revision::bigint AS revision,
    c.kind::text AS kind, c.snapshot_digest::text AS snapshot_digest, c.claim_id::uuid AS claim_id,
    c.claim_expires_at::timestamptz AS claim_expires_at, c.attempts::integer AS attempts,
    c.operation_id::uuid AS operation_id, c.operation_kind::text AS operation_kind, c.snapshot::bytea AS snapshot
FROM delivery_claim_commands(@cell_id::text, sqlc.arg(lease_seconds)::float8, sqlc.arg(batch)::integer)
    AS c(id, tenant_id, environment_uid, cell_id, placement_epoch, revision, kind, snapshot_digest,
         claim_id, claim_expires_at, attempts, operation_id, operation_kind, snapshot);

-- tenantpredicate:exempt
-- name: DeferDeliveryCommand :one
-- False when the claim is not the current claim of a pending command of the cell.
SELECT delivery_defer_command(@cell_id::text, @id::uuid, @claim_id::uuid, sqlc.arg(retry_seconds)::float8, @last_error::text)::boolean AS acted;

-- tenantpredicate:exempt
-- name: FailDeliveryCommand :one
-- False when the claim is not the current claim of a pending command of the cell.
SELECT delivery_fail_command(@cell_id::text, @id::uuid, @claim_id::uuid, @last_error::text)::boolean AS acted;

-- tenantpredicate:exempt
-- name: ListDeliveryRouteSnapshots :many
-- Worker pool: the snapshot of the latest revision of every live environment, across tenants,
-- for the edge's host-to-cell index. Its policy shows the worker every row.
SELECT e.tenant_id::text AS tenant_id, r.snapshot::bytea AS snapshot
FROM delivery_environments e
JOIN delivery_revisions r ON r.environment_uid = e.environment_uid AND r.revision = e.last_revision
WHERE e.deleted_at IS NULL
ORDER BY e.tenant_id, e.environment_uid;

-- tenantpredicate:exempt
-- name: DeliveryCellSignals :many
-- Worker pool, across tenants: per registered cell, its pending commands, when the oldest
-- of them was recorded, the time the oldest of those due became due, and when its agent
-- last claimed, read on the database's clock. A claimed command is due again only when its
-- claim expires.
SELECT c.cell_id::text AS cell_id, c.status::text AS status,
    count(d.id)::bigint AS pending,
    min(d.created_at)::timestamptz AS oldest_pending_at,
    min(d.next_attempt_at) FILTER (WHERE d.next_attempt_at <= clock_timestamp())::timestamptz AS oldest_due_at,
    k.last_claim_at::timestamptz AS last_claim_at,
    clock_timestamp()::timestamptz AS observed_at
FROM cells c
LEFT JOIN delivery_commands d ON d.cell_id = c.cell_id AND d.state = 'pending'
LEFT JOIN delivery_cell_claims k ON k.cell_id = c.cell_id
GROUP BY c.cell_id, c.status, k.last_claim_at
ORDER BY c.cell_id;
