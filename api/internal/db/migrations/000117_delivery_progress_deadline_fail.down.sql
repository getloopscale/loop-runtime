-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Takes this migration back. An operation the function failed stays failed: its terminal is 000106's.
BEGIN;
DROP FUNCTION delivery_fail_on_progress_deadline(UUID, UUID, FLOAT8);
COMMIT;
