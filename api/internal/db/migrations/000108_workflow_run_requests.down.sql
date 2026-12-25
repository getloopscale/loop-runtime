-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

BEGIN;

DROP FUNCTION workflow_run_cancel(TEXT, UUID);
DROP FUNCTION workflow_retry(TEXT, UUID, UUID, TEXT, INTEGER);
DROP FUNCTION workflow_start(TEXT, UUID, UUID, TEXT, BIGINT, TEXT[], INTEGER[], BIGINT[], BIGINT[], BYTEA[],
    INTEGER, INTEGER, INTEGER, INTEGER);
DROP FUNCTION workflow_request_recorded(UUID, UUID, TEXT, TEXT, TEXT, UUID);
DROP FUNCTION workflow_capacity_check(TEXT, INTEGER, UUID);
DROP FUNCTION workflow_request_isolation_check();
DROP FUNCTION workflow_run_event(public.workflow_runs, TEXT);
DROP FUNCTION workflow_run_lock(UUID, TEXT);
DROP FUNCTION workflow_request_lock(TEXT);

COMMIT;
