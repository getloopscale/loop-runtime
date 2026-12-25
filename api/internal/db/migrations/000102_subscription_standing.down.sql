-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The CHECK of 000001 has no room for incomplete_expired or paused. A row in either status
-- stops the rollback with its count, instead of rewriting a status Stripe set. The count
-- lifts FORCE ROW LEVEL SECURITY for itself, as the up migration's backfill does: without a
-- tenant scope it would count no row.

BEGIN;

ALTER TABLE subscriptions NO FORCE ROW LEVEL SECURITY;
DO $$
DECLARE
    held BIGINT;
BEGIN
    SELECT count(*) INTO held FROM subscriptions WHERE status IN ('incomplete_expired', 'paused');
    IF held > 0 THEN
        RAISE EXCEPTION '% subscription(s) are incomplete_expired or paused, which 000001 cannot hold; resolve them before rolling back 000102', held;
    END IF;
END
$$;
ALTER TABLE subscriptions FORCE ROW LEVEL SECURITY;

DROP TRIGGER subscriptions_notify_standing ON subscriptions;
DROP FUNCTION subscriptions_notify_standing();

ALTER TABLE subscriptions DROP CONSTRAINT subscriptions_delinquent_since_check;
DROP TRIGGER subscriptions_derive_delinquent_since ON subscriptions;
DROP FUNCTION subscriptions_derive_delinquent_since();
ALTER TABLE subscriptions DROP COLUMN delinquent_since;

ALTER TABLE subscriptions DROP CONSTRAINT subscriptions_status_check;
ALTER TABLE subscriptions ADD CONSTRAINT subscriptions_status_check
    CHECK (status IN ('active', 'past_due', 'canceled', 'incomplete', 'trialing', 'unpaid'));

COMMIT;
