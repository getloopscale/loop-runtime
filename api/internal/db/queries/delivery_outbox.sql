-- queries/delivery_outbox.sql: the delivery outbox (migration 000092, #1094). Every write
-- is a call to one of the migration's functions, which hold the rules of each transition;
-- the serving roles may only read the tables.

-- name: RegisterDeliveryEnvironment :one
-- Gives the environment its UUID, or returns the live one with the same name.
SELECT * FROM delivery_register_environment(@tenant_id::text, @project_id::text, @environment::text, @cell_id::text);

-- name: LiveDeliveryEnvironment :one
-- The live environment of the name (uq_delivery_environments_live), read in the tenant the
-- session is scoped to. No row: the environment is not registered for delivery.
SELECT * FROM delivery_environments
WHERE tenant_id = @tenant_id AND project_id = @project_id AND environment = @environment
    AND deleted_at IS NULL;

-- name: LiveDeliveryEnvironmentsOfProject :many
-- The live environments of a project, in name order, read in the tenant the session is
-- scoped to: every environment the deletion of the project has to retire, deployed or not.
SELECT * FROM delivery_environments
WHERE tenant_id = @tenant_id AND project_id = @project_id AND deleted_at IS NULL
ORDER BY environment;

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
    c.operation_id::uuid AS operation_id, c.operation_kind::text AS operation_kind, c.snapshot::bytea AS snapshot,
    c.restore_generation::bigint AS restore_generation
FROM delivery_claim_commands(@cell_id::text, sqlc.arg(lease_seconds)::float8, sqlc.arg(batch)::integer)
    AS c(id, tenant_id, environment_uid, cell_id, placement_epoch, revision, kind, snapshot_digest,
         claim_id, claim_expires_at, attempts, operation_id, operation_kind, snapshot, restore_generation);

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
-- for the edge's host-to-cell index. Its policy shows the worker every row. An environment
-- whose deletion is recorded serves nothing, so it leaves the index before its cells
-- confirm; its latest revision is the deletion's, whose snapshot is no render.
SELECT e.tenant_id::text AS tenant_id, r.snapshot::bytea AS snapshot
FROM delivery_environments e
JOIN delivery_revisions r ON r.environment_uid = e.environment_uid AND r.revision = e.last_revision
WHERE e.deleted_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM delivery_deletions d WHERE d.environment_uid = e.environment_uid)
ORDER BY e.tenant_id, e.environment_uid;
