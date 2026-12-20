-- environment_demands: what each environment's pods were admitted to request on
-- their cell, and the part of it a reservation still holds (#1027). Read and
-- written by the placement engine under the placement lock, on the worker pool.

-- name: GetEnvironmentDemand :one
SELECT cell_id, cpu_millis, memory_bytes, reserved_cpu_millis, reserved_memory_bytes, admitted_at
FROM environment_demands
WHERE tenant_id = $1 AND project_id = $2 AND environment = $3;

-- name: UpsertEnvironmentDemand :exec
INSERT INTO environment_demands (
    tenant_id, project_id, environment, cell_id,
    cpu_millis, memory_bytes, reserved_cpu_millis, reserved_memory_bytes, admitted_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (tenant_id, project_id, environment) DO UPDATE SET
    cell_id               = EXCLUDED.cell_id,
    cpu_millis            = EXCLUDED.cpu_millis,
    memory_bytes          = EXCLUDED.memory_bytes,
    reserved_cpu_millis   = EXCLUDED.reserved_cpu_millis,
    reserved_memory_bytes = EXCLUDED.reserved_memory_bytes,
    admitted_at           = EXCLUDED.admitted_at;

-- What the environments of a cell admitted after an instant still reserve there.
-- Cross-tenant on purpose: a cell's capacity is shared by all its tenants, and the
-- placement engine reads it on the worker pool.
-- tenantpredicate:exempt
-- name: SumCellReservationsSince :one
SELECT COALESCE(SUM(reserved_cpu_millis), 0)::bigint AS cpu_millis,
       COALESCE(SUM(reserved_memory_bytes), 0)::bigint AS memory_bytes
FROM environment_demands
WHERE cell_id = $1 AND admitted_at > $2;

-- name: DeleteEnvironmentDemand :exec
-- Forgets what a deleted environment admitted, so one recreated under the same
-- name is measured from nothing.
DELETE FROM environment_demands
WHERE tenant_id = $1 AND project_id = $2 AND environment = $3;
