-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Takes this migration back: the worker role no longer evaluates workflow_run_stopped.
BEGIN;

REVOKE EXECUTE ON FUNCTION workflow_run_stopped(public.workflow_runs) FROM loop_runtime_worker;

COMMIT;
