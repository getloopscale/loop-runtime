-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- What a tenant deletion's last attempt stopped at, for GET /api/v1/tenants/{id}/deletion
-- (#2002). last_error keeps the message the team's owner reads; last_error_code names it for
-- the CLI and the dashboard, and last_error_kind says whether the deletion waits for something
-- that ends on its own or failed and is retried with backoff.
--
-- subscriptions.cancel_at_period_end is what the console's Stripe webhook reads from the
-- subscription: the customer cancelled it and Stripe ends it when its period closes. Deleting
-- the Account's last team is then accepted, and the purge waits for the subscription to end.
BEGIN;

ALTER TABLE tenants_pending_deletion
    ADD COLUMN last_error_code TEXT,
    ADD COLUMN last_error_kind TEXT CHECK (last_error_kind IN ('waiting', 'error'));

ALTER TABLE subscriptions
    ADD COLUMN cancel_at_period_end BOOLEAN NOT NULL DEFAULT false;

COMMIT;
