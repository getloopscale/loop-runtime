-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The worker that carries out a tenant deletion once its grace period ends (#874). A pending
-- row is 'pending' while it can still be restored and 'deleting' from the moment a worker
-- claims it; the claim and the restore are each one conditional statement on this row, so
-- one of them wins and the other finds nothing to do. lease_token fences a worker whose
-- lease ran out: every later statement of an attempt names the token it claimed with, so a
-- second worker that took the row over is the only one whose purge can commit.
BEGIN;

ALTER TABLE tenants_pending_deletion
    ADD COLUMN state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'deleting')),
    ADD COLUMN step TEXT NOT NULL DEFAULT '',
    ADD COLUMN started_at TIMESTAMPTZ,
    ADD COLUMN next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    ADD COLUMN lease_until TIMESTAMPTZ,
    ADD COLUMN lease_token UUID;

COMMIT;
