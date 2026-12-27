-- queries/delivery_decision.sql: the decision that ends a delivery operation (migration
-- 000107). Every write is a call to one of the migration's functions.

-- tenantpredicate:exempt
-- name: RequestDeliveryCertification :one
-- Worker pool, across tenants: a certification request for the environment's operation in
-- flight, or the one still current. Raises LD001, LD006 or LD020.
SELECT q.outcome::text AS outcome, q.request_id::uuid AS request_id, q.operation_id::uuid AS operation_id,
    COALESCE(q.revision, 0)::bigint AS revision, q.issued_at::timestamptz AS issued_at,
    q.valid_until::timestamptz AS valid_until
FROM delivery_request_certification(@environment_uid::uuid, @validity_seconds::float8)
    AS q(outcome, request_id, operation_id, revision, issued_at, valid_until);

-- tenantpredicate:exempt
-- name: DecideDelivery :one
-- Worker pool, across tenants: the one decision on a certification request. Raises LD001,
-- LD006, LD020 or LD034.
SELECT d.outcome::text AS outcome, d.operation_id::uuid AS operation_id, d.revision::bigint AS revision,
    d.reason::text AS reason
FROM delivery_decide(@environment_uid::uuid, @request_id::uuid) AS d(outcome, operation_id, revision, reason);

-- name: CancelDelivery :one
-- The cancellation of the environment's operation, the other outcome of the decision.
-- Raises LD001, LD006, LD020 or LD030. A pending operation (000113) has no revision: 0,
-- which no revision is (revisions start at 1).
SELECT c.outcome::text AS outcome, c.operation_id::uuid AS operation_id, COALESCE(c.revision, 0)::bigint AS revision,
    c.reason::text AS reason
FROM delivery_cancel(@tenant_id::text, @environment_uid::uuid, @operation_id::uuid)
    AS c(outcome, operation_id, revision, reason);

-- tenantpredicate:exempt
-- name: DeliveryEnvironmentsToDecide :many
-- Worker pool, across tenants: the serving environments whose operation in flight ends by a
-- decision (an operation of 000106 in flight; a revision recorded without one ends by its settlement,
-- and a starting one is rendered first),
-- in UUID order after @after, at most @batch. The decision worker's pass.
SELECT e.environment_uid::uuid AS environment_uid
FROM delivery_environments e
JOIN delivery_operations o ON o.environment_uid = e.environment_uid AND o.operation_id = e.inflight_operation_id
WHERE e.recovery_mode = 'serving' AND o.state = 'in_flight' AND e.environment_uid > @after::uuid
ORDER BY e.environment_uid
LIMIT @batch::int;

-- name: FailDeliveryOnProgressDeadline :one
-- Worker pool, across tenants: the failure of the environment's operation in flight whose
-- progress deadline ran out (migration delivery_progress_deadline_fail). Raises LD001, LD006, LD020 or LD030. A
-- pending operation has no revision: 0.
SELECT f.outcome::text AS outcome, f.operation_id::uuid AS operation_id, COALESCE(f.revision, 0)::bigint AS revision,
    f.reason::text AS reason
FROM delivery_fail_on_progress_deadline(@environment_uid::uuid, @operation_id::uuid, @budget_seconds::float8)
    AS f(outcome, operation_id, revision, reason);
-- tenantpredicate:exempt
-- name: DeliveryEnvironmentsToRender :many
-- Worker pool, across tenants: the serving environments whose operation is starting
-- (migration delivery_configuration_operations), in UUID order after @after, at most @batch. The decision worker
-- renders them before it decides.
SELECT e.environment_uid::uuid AS environment_uid
FROM delivery_environments e
JOIN delivery_operations o ON o.environment_uid = e.environment_uid AND o.operation_id = e.inflight_operation_id
WHERE e.recovery_mode = 'serving' AND o.state = 'starting' AND e.environment_uid > @after::uuid
ORDER BY e.environment_uid
LIMIT @batch::int;

-- tenantpredicate:exempt
-- name: DeliveryRenderInput :many
-- Worker pool, across tenants: what the environment's starting operation renders; no row
-- when none starts.
SELECT i.tenant_id::text AS tenant_id, i.operation_id::uuid AS operation_id, i.operation_kind::text AS operation_kind,
    COALESCE(i.release_id, '')::text AS release_id, i.changes::jsonb AS changes,
    i.configurations::jsonb AS configurations, i.starting_at::timestamptz AS starting_at,
    i.started_for::float8 AS started_for
FROM delivery_render_input(@environment_uid::uuid)
    AS i(tenant_id, operation_id, operation_kind, release_id, changes, configurations, starting_at, started_for);

-- tenantpredicate:exempt
-- name: RenderDeliveryOperation :one
-- Worker pool, across tenants: records the render of the starting operation. Raises LD001,
-- LD006, LD007, LD020 or LD030.
SELECT r.outcome::text AS outcome, COALESCE(r.revision, 0)::bigint AS revision
FROM delivery_render_operation(@environment_uid::uuid, @operation_id::uuid, @changes::jsonb, @snapshot::bytea)
    AS r(outcome, revision);

-- tenantpredicate:exempt
-- name: FailDeliveryRender :one
-- Worker pool, across tenants: fails the starting operation whose render cannot be made
-- (MANIFEST_RENDER_FAILED). Raises LD001, LD006, LD007 or LD020.
SELECT f.outcome::text AS outcome, COALESCE(f.event_id, 0)::bigint AS event_id
FROM delivery_fail_render(@environment_uid::uuid, @operation_id::uuid, @changes::jsonb, @reason::text) AS f(outcome, event_id);

-- tenantpredicate:exempt
-- name: ClaimEndedDeliveryRollbacks :many
-- Worker pool, across tenants: at most @batch rollbacks through the outbox whose record closed
-- and that no claim took yet, marked counted (migration 000123). The rollback counter's pass.
SELECT c.tenant_id::text AS tenant_id, c.environment::text AS environment, c.status::text AS status
FROM delivery_claim_ended_rollbacks(@batch::int) AS c;
