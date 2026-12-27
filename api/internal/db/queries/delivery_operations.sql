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

-- name: RequestDeliveryOperation :one
-- Asks for the operation (migrations 000113, 000115): started (in flight, or starting for the
-- decision worker to render), pending or replayed. Revision is 0 for an operation that has
-- recorded none yet (revisions start at 1). Raises LD001, LD002, LD005, LD006, LD007 or LD020.
SELECT r.outcome::text AS outcome, r.state::text AS state, COALESCE(r.revision, 0)::bigint AS revision,
    r.superseded_operation_ids::uuid[] AS superseded_operation_ids
FROM delivery_request_operation(@tenant_id::text, @environment_uid::uuid, @operation_id::uuid,
    @operation_kind::text, @request_digest::text, sqlc.narg(snapshot)::bytea, sqlc.narg(release_id)::text,
    sqlc.narg(source_environment_uid)::uuid, @correlation_id::text, sqlc.narg(configuration)::jsonb,
    sqlc.narg(configuration_version)::bigint)
    AS r(outcome, state, revision, superseded_operation_ids);

-- name: DeliveryOperationsOfEnvironment :many
SELECT * FROM delivery_operations
WHERE tenant_id = @tenant_id AND environment_uid = @environment_uid
ORDER BY revision;

-- name: DeliveryConfigurationVersion :one
-- The environment's configuration version (migration 000115), under the tenant's scope: what
-- a request with a snapshot rendered now carries. Raises LD001 or LD006.
SELECT delivery_configuration_version(@tenant_id::text, @environment_uid::uuid)::bigint AS configuration_version;

-- name: ReleaseHasDeliveryOperation :one
-- Whether a delivery operation names the release: the release of a deploy asked for through
-- the outbox, recorded in the transaction that asked for it.
SELECT EXISTS (
    SELECT 1 FROM delivery_operations WHERE tenant_id = @tenant_id AND release_id = @release_id
)::boolean AS named;

-- name: DeliveryChangeRelease :one
-- The release a change of configuration asked for now renders with: the starting deploy's,
-- which the change folds into; with none, the pending deploy's, which it folds into too; with
-- neither, the release of the deploy in flight, which the change waits for and which the
-- environment serves once it succeeds; with none of them, the release the environment serves
-- (delivery_served_release). Empty when there is none.
SELECT COALESCE(
    (SELECT o.release_id FROM delivery_operations o
     WHERE o.tenant_id = @tenant_id AND o.environment_uid = @environment_uid
       AND o.state = 'starting' AND o.release_id IS NOT NULL),
    (SELECT o.release_id FROM delivery_operations o
     WHERE o.tenant_id = @tenant_id AND o.environment_uid = @environment_uid
       AND o.state = 'pending' AND o.folded_into_operation_id IS NULL AND o.release_id IS NOT NULL),
    (SELECT o.release_id FROM delivery_operations o
     WHERE o.tenant_id = @tenant_id AND o.environment_uid = @environment_uid
       AND o.state = 'in_flight' AND o.release_id IS NOT NULL),
    (SELECT o.release_id FROM delivery_operations o
     WHERE o.tenant_id = @tenant_id AND o.environment_uid = @environment_uid
       AND o.state = 'succeeded' AND o.release_id IS NOT NULL
     ORDER BY o.revision DESC LIMIT 1),
    '')::text AS release_id;

-- name: DeliveryNewestChange :many
-- The newest change of configuration of a kind, the environment's desired value of that kind:
-- no row when the environment never had one.
SELECT o.operation_id::uuid AS operation_id, o.state::text AS state, o.configuration::jsonb AS configuration,
    o.configuration_seq::bigint AS configuration_seq, COALESCE(o.reason_code, '')::text AS reason_code,
    COALESCE(o.reason, '')::text AS reason, o.created_at
FROM delivery_operations o
WHERE o.tenant_id = @tenant_id AND o.environment_uid = @environment_uid
  AND o.operation_kind = @operation_kind AND o.configuration_seq IS NOT NULL
ORDER BY o.configuration_seq DESC
LIMIT 1;
