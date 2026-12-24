-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Pending and dead deliveries lose their payload with the columns: roll back only with the
-- inbox drained (loop_runtime_github_webhook_inbox_pending and _dead at 0).

BEGIN;

DROP INDEX IF EXISTS idx_webhook_deliveries_subject;
DROP INDEX IF EXISTS idx_webhook_deliveries_completed;
DROP INDEX IF EXISTS idx_webhook_deliveries_due;

ALTER TABLE github_webhook_deliveries
    DROP CONSTRAINT IF EXISTS github_webhook_deliveries_last_error_size_check,
    DROP CONSTRAINT IF EXISTS github_webhook_deliveries_completed_at_check,
    DROP CONSTRAINT IF EXISTS github_webhook_deliveries_pending_payload_check,
    DROP CONSTRAINT IF EXISTS github_webhook_deliveries_payload_size_check,
    DROP CONSTRAINT IF EXISTS github_webhook_deliveries_state_check,
    DROP COLUMN IF EXISTS seq,
    DROP COLUMN IF EXISTS subject,
    DROP COLUMN IF EXISTS completed_at,
    DROP COLUMN IF EXISTS last_error,
    DROP COLUMN IF EXISTS lease_token,
    DROP COLUMN IF EXISTS lease_until,
    DROP COLUMN IF EXISTS next_attempt_at,
    DROP COLUMN IF EXISTS attempts,
    DROP COLUMN IF EXISTS state,
    DROP COLUMN IF EXISTS payload;

COMMIT;
