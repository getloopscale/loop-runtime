-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

BEGIN;

DROP FUNCTION workflow_run_cell_report(TEXT, UUID, SMALLINT, UUID, BIGINT, TEXT, TEXT, TEXT, TEXT, TEXT, BOOLEAN,
    TEXT[], TEXT[], TEXT[]);
DROP FUNCTION workflow_run_admit(UUID, TEXT, TEXT);
DROP FUNCTION workflow_run_cell_ack(TEXT, UUID, SMALLINT, TEXT);
DROP FUNCTION workflow_run_cell_due(TEXT, INTEGER);

COMMIT;
