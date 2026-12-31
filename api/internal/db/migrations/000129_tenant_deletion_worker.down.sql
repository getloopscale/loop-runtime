-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Takes this migration back: the pending rows lose the worker's state.
BEGIN;

ALTER TABLE tenants_pending_deletion
    DROP COLUMN lease_token,
    DROP COLUMN lease_until,
    DROP COLUMN next_attempt_at,
    DROP COLUMN started_at,
    DROP COLUMN step,
    DROP COLUMN state;

COMMIT;
