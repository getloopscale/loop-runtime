-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The user who asked for a tenant's deletion, by identity id, kept past the purge (#2030). The
-- purge removes the tenant and every membership, so GET /api/v1/tenants/{id}/deletion can no
-- longer authorize the request by a membership: the tombstone's requested_by_user_id is how the
-- API tells the user who asked that the team is gone (410), and anyone else nothing. requested_by
-- keeps the email, which can change or pass to another identity. NULL for a deletion an operator
-- or the platform asked for, and for the rows written before this migration.
BEGIN;

ALTER TABLE tenants_pending_deletion
    ADD COLUMN requested_by_user_id TEXT;

ALTER TABLE tenant_tombstones
    ADD COLUMN requested_by_user_id TEXT;

COMMIT;
