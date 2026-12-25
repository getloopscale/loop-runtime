-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

BEGIN;

DROP FUNCTION workflow_run_tick_deadline(UUID);
DROP FUNCTION workflow_results_probe();
DROP FUNCTION workflow_run_collect_output(UUID);
DROP FUNCTION workflow_run_seal(UUID, TEXT);
DROP FUNCTION workflow_run_may_seal(UUID, TEXT);
DROP FUNCTION workflow_run_seal_allowed(public.workflow_runs, TEXT);
DROP FUNCTION workflow_run_record_output(UUID, TEXT, TEXT, TEXT, TEXT, BIGINT, TEXT, BIGINT, TEXT);
DROP FUNCTION workflow_run_grant_upload(UUID, TEXT, TEXT);
DROP FUNCTION workflow_run_key_of_no_use(public.workflow_runs);
DROP FUNCTION workflow_clock_slot(INTEGER);

COMMIT;
