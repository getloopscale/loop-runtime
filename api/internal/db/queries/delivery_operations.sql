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
-- Asks for the operation (migrations delivery_pending_operations and delivery_configuration_operations): started (in flight, or starting for the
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

-- name: ReleaseHasDeliveryOperation :one
-- Whether a delivery operation names the release: the release of a deploy asked for through
-- the outbox, recorded in the transaction that asked for it.
SELECT EXISTS (
    SELECT 1 FROM delivery_operations WHERE tenant_id = @tenant_id AND release_id = @release_id
)::boolean AS named;

-- name: DeliveryConfigurationVersion :one
-- The environment's configuration version (migration delivery_configuration_operations), under the tenant's scope: what
-- a request with a snapshot rendered now carries. Raises LD001 or LD006.
SELECT delivery_configuration_version(@tenant_id::text, @environment_uid::uuid)::bigint AS configuration_version;

-- name: DeliveryEnvironmentsEmptiness :many
-- The live environments of the name registered for delivery, of the project when one is named,
-- in the tenant the session is scoped to, and whether each one is Empty (migration
-- delivery_remove_app): the newest succeeded operation that carries a release is a remove_app.
-- A deploy, rollback or promote that succeeds after it serves a release again.
SELECT e.project_id, COALESCE((
    SELECT o.operation_kind = 'remove_app' FROM delivery_operations o
    WHERE o.tenant_id = e.tenant_id AND o.environment_uid = e.environment_uid
      AND o.state = 'succeeded' AND o.release_id IS NOT NULL
    ORDER BY o.revision DESC LIMIT 1), false)::boolean AS empty
FROM delivery_environments e
WHERE e.tenant_id = @tenant_id AND e.environment = @environment AND e.deleted_at IS NULL
  AND (@project_id::text = '' OR e.project_id = @project_id::text)
ORDER BY e.project_id;

-- name: LastActiveDeliveryRelease :one
-- The release a rollback "to the previous release" of an environment registered for delivery
-- brings back: the release of the environment's succeeded operation of the highest revision
-- whose release is SUPERSEDED, which is the release that was ACTIVE last before the one that
-- is now. A failed or cancelled operation's release never ran, and is never the answer.
SELECT r.id AS release_id FROM delivery_operations o
JOIN releases r ON r.tenant_id = o.tenant_id AND r.id = o.release_id
WHERE o.tenant_id = @tenant_id AND o.environment_uid = @environment_uid
  AND o.state = 'succeeded' AND r.status = 'SUPERSEDED'
ORDER BY o.revision DESC
LIMIT 1;

-- name: DeliveryPauseState :one
-- The pause of an environment registered for delivery, from its pause and resume operations,
-- the only record of it (ports.DeliveryPauseState). A pause and a resume take configuration
-- numbers from one sequence per environment, so the newest by configuration_seq is the last
-- one asked for. requested: the newest that has not failed, been cancelled or superseded is a
-- pause. effective: the newest that succeeded is a pause. operation_recorded: the operation
-- the caller is about to ask for is already recorded.
SELECT
    COALESCE((
        SELECT o.operation_kind = 'pause' FROM delivery_operations o
        WHERE o.tenant_id = @tenant_id AND o.environment_uid = @environment_uid::uuid
          AND o.operation_kind IN ('pause', 'resume')
          AND o.state IN ('pending', 'starting', 'in_flight', 'succeeded')
        ORDER BY o.configuration_seq DESC LIMIT 1), false)::boolean AS requested,
    COALESCE((
        SELECT o.operation_kind = 'pause' FROM delivery_operations o
        WHERE o.tenant_id = @tenant_id AND o.environment_uid = @environment_uid::uuid
          AND o.operation_kind IN ('pause', 'resume') AND o.state = 'succeeded'
        ORDER BY o.configuration_seq DESC LIMIT 1), false)::boolean AS effective,
    EXISTS (
        SELECT 1 FROM delivery_operations o
        WHERE o.tenant_id = @tenant_id AND o.operation_id = @operation_id::uuid
    )::boolean AS operation_recorded;

-- name: DeliveryEnvironmentsHealthOfTenant :many
-- Every live environment of the tenant registered for delivery, with its pause read as
-- DeliveryPauseState reads it, from its pause and resume operations, and the components of the
-- last status its cell reported for its ACTIVE revision: NULL while the cell has reported none
-- for it, as when the status it holds is a candidate's. The environments list answers it.
SELECT e.project_id, e.environment,
    COALESCE((
        SELECT o.operation_kind = 'pause' FROM delivery_operations o
        WHERE o.tenant_id = e.tenant_id AND o.environment_uid = e.environment_uid
          AND o.operation_kind IN ('pause', 'resume')
          AND o.state IN ('pending', 'starting', 'in_flight', 'succeeded')
        ORDER BY o.configuration_seq DESC LIMIT 1), false)::boolean AS requested,
    COALESCE((
        SELECT o.operation_kind = 'pause' FROM delivery_operations o
        WHERE o.tenant_id = e.tenant_id AND o.environment_uid = e.environment_uid
          AND o.operation_kind IN ('pause', 'resume') AND o.state = 'succeeded'
        ORDER BY o.configuration_seq DESC LIMIT 1), false)::boolean AS effective,
    (SELECT s.status_components FROM delivery_cell_states s
     WHERE s.tenant_id = e.tenant_id AND s.environment_uid = e.environment_uid AND s.cell_id = e.cell_id
       AND s.status_revision IS NOT DISTINCT FROM e.active_revision AND e.active_revision IS NOT NULL
    )::jsonb AS active_components
FROM delivery_environments e
WHERE e.tenant_id = @tenant_id AND e.deleted_at IS NULL
ORDER BY e.project_id, e.environment;
