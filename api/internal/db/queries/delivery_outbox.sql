-- queries/delivery_outbox.sql: the delivery outbox (migration 000092, #1094).

-- name: RegisterDeliveryEnvironment :one
-- Gives the environment its UUID, or returns the live one with the same name. The cell only
-- places a new environment; a live one keeps its own.
INSERT INTO delivery_environments (tenant_id, project_id, environment, cell_id)
VALUES (@tenant_id, @project_id, @environment, @cell_id)
ON CONFLICT (tenant_id, project_id, environment) WHERE deleted_at IS NULL
DO UPDATE SET last_revision = delivery_environments.last_revision
RETURNING *;

-- name: LockDeliveryEnvironment :one
-- Serializes every revision of the environment: the caller's transaction holds the row
-- until it commits.
SELECT * FROM delivery_environments
WHERE tenant_id = @tenant_id AND environment_uid = @environment_uid AND deleted_at IS NULL
FOR UPDATE;

-- name: DeliveryRevisionByOperation :one
SELECT * FROM delivery_revisions
WHERE tenant_id = @tenant_id AND environment_uid = @environment_uid AND operation_id = @operation_id;

-- name: StartDeliveryOperation :one
-- Numbers the revision and makes its operation the one in flight.
UPDATE delivery_environments
SET last_revision = last_revision + 1,
    inflight_operation_id = @operation_id, inflight_operation_kind = @operation_kind::text
WHERE tenant_id = @tenant_id AND environment_uid = @environment_uid AND deleted_at IS NULL
RETURNING *;

-- name: SettleDeliveryOperation :execrows
-- The operation in flight reached its terminal decision.
UPDATE delivery_environments
SET inflight_operation_id = NULL, inflight_operation_kind = NULL
WHERE tenant_id = @tenant_id AND environment_uid = @environment_uid
  AND inflight_operation_id = @operation_id;

-- name: InsertDeliveryRevision :one
INSERT INTO delivery_revisions (environment_uid, revision, tenant_id, placement_epoch, cell_id,
    operation_id, operation_kind, request_digest, snapshot, snapshot_digest)
VALUES (@environment_uid, @revision, @tenant_id, @placement_epoch, @cell_id,
    @operation_id, @operation_kind, @request_digest, @snapshot, @snapshot_digest)
RETURNING *;

-- name: SupersedeDeliveryCommands :execrows
-- The new revision ends the environment's pending command for the same cell when that
-- command's key is older: the cell must never be handed it again, and the guard trigger
-- drops its claim. A pending command with a key at or above the new one is left alone,
-- and the new command then collides with it on the one-pending index.
UPDATE delivery_commands
SET state = 'superseded', completed_at = clock_timestamp(), updated_at = clock_timestamp()
WHERE tenant_id = @tenant_id AND environment_uid = @environment_uid AND cell_id = @cell_id
  AND state = 'pending'
  AND (placement_epoch, revision) < (@placement_epoch::bigint, @revision::bigint);

-- name: InsertDeliveryCommand :one
INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
    revision_cell_id, kind, snapshot_digest, next_attempt_at)
VALUES (@tenant_id, @environment_uid, @cell_id, @placement_epoch, @revision,
    @revision_cell_id, @kind, @snapshot_digest, clock_timestamp())
RETURNING *;

-- name: DeliveryCommandsOfEnvironment :many
SELECT * FROM delivery_commands
WHERE tenant_id = @tenant_id AND environment_uid = @environment_uid
ORDER BY placement_epoch, revision, cell_id, kind;

-- tenantpredicate:exempt
-- name: ClaimDeliveryCommands :many
-- Worker pool, across tenants, bound to one cell: the agent of that cell takes its due
-- commands. A claim moves the command's next attempt to the claim's expiry, so a claimed
-- command is due again only once its claim has expired, and then behind the commands that
-- waited. Each claim gets a new identity; the previous one has no authority left. A
-- command another transaction holds is skipped, never waited for. The batch is chosen
-- once, as an array, so the statement never takes more than batch commands. Times are the
-- database's clock, read once: the claim expires exactly when the command is due again.
UPDATE delivery_commands c
SET claim_id = gen_random_uuid(),
    claim_expires_at = t.expires_at,
    next_attempt_at = t.expires_at,
    attempts = c.attempts + 1,
    updated_at = clock_timestamp()
FROM delivery_revisions r,
    (SELECT clock_timestamp() + make_interval(secs => sqlc.arg(lease_seconds)::float8) AS expires_at) t
WHERE r.environment_uid = c.environment_uid AND r.revision = c.revision
  AND c.id = ANY(ARRAY(
    SELECT d.id FROM delivery_commands d
    WHERE d.cell_id = @cell_id AND d.state = 'pending'
      AND d.next_attempt_at <= clock_timestamp()
    ORDER BY d.next_attempt_at, d.id
    LIMIT @batch
    FOR UPDATE SKIP LOCKED
  ))
RETURNING c.id, c.tenant_id, c.environment_uid, c.cell_id, c.placement_epoch, c.revision,
    c.kind, c.snapshot_digest, c.claim_id, c.claim_expires_at, c.attempts,
    r.operation_id, r.operation_kind, r.snapshot;

-- tenantpredicate:exempt
-- name: LockDeliveryCommandOfCell :one
-- Locks the cell's command before its claim is judged: Defer, Fail and Acknowledge read the
-- claim's expiry only after this lock is held, so a claim that expires while they wait for the row
-- has no authority when they get it.
SELECT * FROM delivery_commands
WHERE id = @id AND cell_id = @cell_id
FOR UPDATE;

-- tenantpredicate:exempt
-- name: DeferDeliveryCommand :execrows
-- The current claim gives the command back, to be taken again after retry_seconds. Runs
-- after LockDeliveryCommandOfCell in the same transaction, which binds the row to the cell.
-- An acknowledged or blocked command keeps the claim it ended under, so the state is
-- checked with the claim.
UPDATE delivery_commands
SET claim_id = NULL, claim_expires_at = NULL,
    next_attempt_at = clock_timestamp() + make_interval(secs => sqlc.arg(retry_seconds)::float8),
    last_error = @last_error, updated_at = clock_timestamp()
WHERE id = @id AND state = 'pending'
  AND claim_id = @claim_id AND claim_expires_at > clock_timestamp();

-- tenantpredicate:exempt
-- name: FailDeliveryCommand :execrows
-- The current claim ends the command with an error no retry can fix; the guard trigger
-- drops the claim. Runs after
-- LockDeliveryCommandOfCell in the same transaction, which binds the row to the cell.
UPDATE delivery_commands
SET state = 'failed', last_error = @last_error, completed_at = clock_timestamp(),
    updated_at = clock_timestamp()
WHERE id = @id AND state = 'pending'
  AND claim_id = @claim_id AND claim_expires_at > clock_timestamp();

-- tenantpredicate:exempt
-- name: DropDeliveryClaim :exec
-- A claim that could not act loses its identity for good, so no clock that reads earlier
-- later can make it current again. Runs after LockDeliveryCommandOfCell, in a transaction
-- the outbox commits itself. An acknowledged or blocked command keeps the claim it ended
-- under (the same reply sent again is recognised by it), so only a pending command
-- matches.
UPDATE delivery_commands
SET claim_id = NULL, claim_expires_at = NULL, updated_at = clock_timestamp()
WHERE id = @id AND claim_id = @claim_id AND state = 'pending';
