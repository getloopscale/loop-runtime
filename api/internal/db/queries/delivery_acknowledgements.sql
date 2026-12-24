-- queries/delivery_acknowledgements.sql: acknowledgements and statuses of the delivery
-- outbox (migrations 000093 and 000104, #1094). The writes are calls to the migration's functions, on
-- the worker pool that serves the cells' agents, bound to the cell the agent authenticated
-- as; each returns its outcome.

-- tenantpredicate:exempt
-- name: AcknowledgeDeliveryCommand :one
SELECT delivery_acknowledge_command(@cell_id::text, @id::uuid, @claim_id::uuid, @resource_uid::text,
    @generation::bigint, @snapshot_digest::text)::text AS outcome;

-- tenantpredicate:exempt
-- name: ReportDeliveryStatus :one
SELECT delivery_report_status(@cell_id::text, @environment_uid::uuid, @version::bigint,
    @resource_uid::text, @epoch::bigint, @revision::bigint, @generation::bigint, @observed_generation::bigint,
    @ready::boolean, @snapshot_digest::text)::text AS outcome;

-- tenantpredicate:exempt
-- name: DeliveryStatusVersions :one
SELECT delivery_status_versions(@cell_id::text, @environment_uids::uuid[])::bigint[] AS versions;

-- name: DeliveryCellStatesOfEnvironment :many
-- Request pool: what each cell acknowledged and last reported for the environment.
SELECT * FROM delivery_cell_states
WHERE tenant_id = @tenant_id AND environment_uid = @environment_uid
ORDER BY cell_id;
