-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

BEGIN;

ALTER TABLE subscriptions
    DROP COLUMN cancel_at_period_end;

ALTER TABLE tenants_pending_deletion
    DROP COLUMN last_error_kind,
    DROP COLUMN last_error_code;

COMMIT;
