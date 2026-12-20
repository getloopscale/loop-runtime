-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- environment_demands: the CPU and memory admitted for each environment's pods (#1027).
--
-- Every deploy and scale is admitted against the reachable capacity of the tenant's cell
-- before it is written to GitOps. A row holds what the environment's pods request as last
-- admitted (cpu_millis, memory_bytes), so the next change measures only its growth, and
-- the part of it the cell's usage sample may not see yet (reserved_*), so a burst of
-- deploys in one sample window cannot overbook the cell. A reservation counts until a
-- sample taken some time after admitted_at, and never past a bound (placement
-- ReservationSettle and ReservationTTL). It lives here, not in memory, because the four
-- API replicas admit under the same placement lock and must see each other's.
--
-- Admission runs on the worker pool (loop_runtime_worker): it sums the reservations of a
-- cell across tenants, as placement counts tenants across tenants.

BEGIN;

CREATE TABLE environment_demands (
    tenant_id             TEXT        NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    project_id            TEXT        NOT NULL,
    environment           TEXT        NOT NULL,
    cell_id               TEXT        NOT NULL,
    cpu_millis            BIGINT      NOT NULL CHECK (cpu_millis >= 0),
    memory_bytes          BIGINT      NOT NULL CHECK (memory_bytes >= 0),
    reserved_cpu_millis   BIGINT      NOT NULL CHECK (reserved_cpu_millis >= 0),
    reserved_memory_bytes BIGINT      NOT NULL CHECK (reserved_memory_bytes >= 0),
    admitted_at           TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (tenant_id, project_id, environment)
);

CREATE INDEX idx_environment_demands_cell_admitted ON environment_demands (cell_id, admitted_at);

ALTER TABLE environment_demands ENABLE ROW LEVEL SECURITY;
ALTER TABLE environment_demands FORCE ROW LEVEL SECURITY;

CREATE POLICY environment_demands_tenant_isolation ON environment_demands
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_worker') THEN
        EXECUTE 'CREATE POLICY environment_demands_worker_cross_tenant ON environment_demands TO loop_runtime_worker USING (true) WITH CHECK (true)';
    END IF;
END
$$;

GRANT SELECT, INSERT, UPDATE, DELETE ON environment_demands TO loop_runtime_worker;

COMMIT;
