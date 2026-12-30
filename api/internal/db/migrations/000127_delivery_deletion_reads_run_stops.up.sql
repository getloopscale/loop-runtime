-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The deletion of an environment marks the environment for its cells' retirement only once
-- every workflow run of the environment settled: terminal, its reservation released and
-- reported stopped by its cell (workflow_run_stopped, 000112). The project deletion worker
-- reads that on the worker pool, so the worker role may evaluate workflow_run_stopped. The
-- function only reads the run and its pods, which the role already selects across tenants.
BEGIN;

GRANT EXECUTE ON FUNCTION workflow_run_stopped(public.workflow_runs) TO loop_runtime_worker;

COMMIT;
