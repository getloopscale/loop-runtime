-- queries/delivery_outbox.sql: the delivery outbox (migration 000092, #1094).

-- name: RegisterDeliveryEnvironment :one
-- Request pool, tenant scoped. Gives the environment its UUID, or returns the live one with
-- the same name. The cell only places a new environment; a live one keeps its own.
INSERT INTO delivery_environments (tenant_id, project_id, environment, cell_id)
VALUES (@tenant_id, @project_id, @environment, @cell_id)
ON CONFLICT (tenant_id, project_id, environment) WHERE deleted_at IS NULL
DO UPDATE SET tenant_id = delivery_environments.tenant_id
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

-- name: AdvanceDeliveryRevision :one
UPDATE delivery_environments SET last_revision = last_revision + 1
WHERE tenant_id = @tenant_id AND environment_uid = @environment_uid AND deleted_at IS NULL
RETURNING *;

-- name: InsertDeliveryRevision :one
INSERT INTO delivery_revisions (environment_uid, revision, tenant_id, placement_epoch, cell_id,
    operation_id, operation_kind, request_digest, snapshot, snapshot_digest)
VALUES (@environment_uid, @revision, @tenant_id, @placement_epoch, @cell_id,
    @operation_id, @operation_kind, @request_digest, @snapshot, @snapshot_digest)
RETURNING *;

-- name: SupersedeDeliveryCommands :execrows
-- A newer key for the same environment and cell ends the pending command: the cell must
-- never be handed it again, and its claim loses its authority with it.
UPDATE delivery_commands
SET state = 'superseded', completed_at = @now, updated_at = @now
WHERE tenant_id = @tenant_id AND environment_uid = @environment_uid AND cell_id = @cell_id
  AND state = 'pending'
  AND (placement_epoch, revision) < (@placement_epoch::bigint, @revision::bigint);

-- name: InsertDeliveryCommand :one
INSERT INTO delivery_commands (tenant_id, environment_uid, cell_id, placement_epoch, revision,
    kind, snapshot_digest, next_attempt_at, created_at, updated_at)
VALUES (@tenant_id, @environment_uid, @cell_id, @placement_epoch, @revision,
    @kind, @snapshot_digest, @now, @now, @now)
RETURNING *;

-- name: DeliveryCommandsOfEnvironment :many
SELECT * FROM delivery_commands
WHERE tenant_id = @tenant_id AND environment_uid = @environment_uid
ORDER BY placement_epoch, revision, cell_id, kind;

-- tenantpredicate:exempt
-- name: ClaimDeliveryCommands :many
-- Worker pool, across tenants, bound to one cell: the agent of that cell takes its due
-- commands no current claim holds. Each claim gets a new identity; the previous one, if
-- it expired, has no authority left. A command another transaction holds is skipped, never
-- waited for.
UPDATE delivery_commands c
SET claim_id = gen_random_uuid(),
    claim_expires_at = sqlc.arg(now)::timestamptz + make_interval(secs => sqlc.arg(lease_seconds)::float8),
    attempts = c.attempts + 1,
    updated_at = sqlc.arg(now)::timestamptz
FROM delivery_revisions r
WHERE r.environment_uid = c.environment_uid AND r.revision = c.revision
  AND c.id IN (
    SELECT d.id FROM delivery_commands d
    WHERE d.cell_id = @cell_id AND d.state = 'pending'
      AND d.next_attempt_at <= sqlc.arg(now)::timestamptz
      AND (d.claim_expires_at IS NULL OR d.claim_expires_at <= sqlc.arg(now)::timestamptz)
    ORDER BY d.next_attempt_at, d.id
    LIMIT @batch
    FOR UPDATE SKIP LOCKED
  )
RETURNING c.id, c.tenant_id, c.environment_uid, c.cell_id, c.placement_epoch, c.revision,
    c.kind, c.snapshot_digest, c.claim_id, c.claim_expires_at, c.attempts, r.snapshot;

-- tenantpredicate:exempt
-- name: DeferDeliveryCommand :execrows
-- The current claim gives the command back, to be taken again at retry_at.
UPDATE delivery_commands
SET claim_id = NULL, claim_expires_at = NULL, next_attempt_at = @retry_at,
    last_error = @last_error, updated_at = sqlc.arg(now)::timestamptz
WHERE id = @id AND cell_id = @cell_id AND state = 'pending'
  AND claim_id = @claim_id AND claim_expires_at > sqlc.arg(now)::timestamptz;

-- tenantpredicate:exempt
-- name: FailDeliveryCommand :execrows
-- The current claim ends the command with an error no retry can fix.
UPDATE delivery_commands
SET state = 'failed', last_error = @last_error, completed_at = sqlc.arg(now)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE id = @id AND cell_id = @cell_id AND state = 'pending'
  AND claim_id = @claim_id AND claim_expires_at > sqlc.arg(now)::timestamptz;
