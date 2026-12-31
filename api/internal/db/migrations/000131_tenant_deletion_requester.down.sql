-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

BEGIN;

ALTER TABLE tenant_tombstones
    DROP COLUMN requested_by_user_id;

ALTER TABLE tenants_pending_deletion
    DROP COLUMN requested_by_user_id;

COMMIT;
