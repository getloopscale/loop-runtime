-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

BEGIN;

REVOKE EXECUTE ON FUNCTION workflow_run_cancel(TEXT, UUID),
    workflow_run_cell_due(TEXT, INTEGER),
    workflow_run_cell_ack(TEXT, UUID, SMALLINT, TEXT),
    workflow_run_admit(UUID, TEXT, TEXT),
    workflow_run_cell_report(TEXT, UUID, SMALLINT, UUID, BIGINT, TEXT, TEXT, TEXT, TEXT, TEXT, BOOLEAN, TEXT[],
        TEXT[], TEXT[]),
    workflow_run_grant_upload(UUID, TEXT, TEXT),
    workflow_run_record_output(UUID, TEXT, TEXT, TEXT, TEXT, BIGINT, TEXT, BIGINT, TEXT),
    workflow_run_may_seal(UUID, TEXT), workflow_run_seal(UUID, TEXT),
    workflow_run_collect_output(UUID), workflow_results_probe(), workflow_run_tick_deadline(UUID)
    FROM loop_runtime_worker;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'REVOKE EXECUTE ON FUNCTION '
             || 'workflow_start(TEXT, UUID, UUID, TEXT, BIGINT, TEXT[], INTEGER[], BIGINT[], BIGINT[], BYTEA[], '
             || 'INTEGER, INTEGER, INTEGER, INTEGER), '
             || 'workflow_retry(TEXT, UUID, UUID, TEXT, INTEGER), '
             || 'workflow_run_cancel(TEXT, UUID) FROM loop_runtime_api';
    END IF;
END
$$;
DROP FUNCTION workflow_run_resolve(TEXT, UUID);
DROP FUNCTION workflow_run_decide(UUID);
DROP FUNCTION workflow_run_end(UUID, TEXT, TEXT, UUID);
DROP FUNCTION workflow_run_stopped(public.workflow_runs);
DROP FUNCTION workflow_run_has_eligible(public.workflow_runs);
DROP FUNCTION workflow_run_first_contender(public.workflow_runs);

COMMIT;
