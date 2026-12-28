-- queries/delivery_repair.sql: the delivery repair sweep (migration 000135). Every call is
-- one of the migration's functions.

-- tenantpredicate:exempt
-- name: DeliveryRepairCandidates :many
-- Worker pool, across tenants: the environments a pass of the repair sweep looks at, in
-- UUID order after @after, at most @batch.
SELECT c.environment_uid::uuid AS environment_uid
FROM delivery_repair_candidates(@after::uuid, @batch::int) AS c(environment_uid);

-- tenantpredicate:exempt
-- name: RepairDeliveryEnvironment :one
-- Worker pool, across tenants: repair one environment, in a transaction of its own under
-- READ COMMITTED. Raises LD006, LD007 or LD035. The key is 0, 0 when the outcome is
-- nothing.
SELECT r.outcome::text AS outcome, r.reason::text AS reason,
    COALESCE(r.placement_epoch, 0)::bigint AS placement_epoch, COALESCE(r.revision, 0)::bigint AS revision
FROM delivery_repair_environment(@environment_uid::uuid) AS r(outcome, reason, placement_epoch, revision);
