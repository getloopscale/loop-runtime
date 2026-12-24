-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The subscription mirror the billing standing is read from (#1388).
--
-- subscriptions mirrors each Account's Stripe subscription; loop-console's webhook writes
-- it. The runtime decides from it what the Account's workloads may do
-- (api/internal/billing/standing). Three changes:
--
-- 1. status accepts every status Stripe sends. The CHECK of 000001 lacked
--    incomplete_expired and paused, so a webhook carrying either failed on every delivery
--    and the row kept its previous status (#1398).
-- 2. delinquent_since is when the mirror first saw the subscription past_due or unpaid;
--    the grace period is counted from it. The database derives it from status, so every
--    writer gets the same rule: set to the transaction time when the status becomes
--    delinquent, kept while it stays delinquent (past_due to unpaid), cleared when it
--    leaves. A writer that writes the column itself is refused. A CHECK holds the result.
--    The time is when the mirror learned of it, never earlier, so a late webhook can only
--    lengthen the grace period, never shorten it.
-- 3. A commit that changes status or plan notifies loop_runtime_billing_standing with the
--    account id, so the runtime's reconciler acts at once instead of at its next scan.
--    The webhook writes the period and the price on every event; a write that leaves
--    status and plan as they were sends nothing. Losing a notification costs only time:
--    the reconciler also scans.

BEGIN;

ALTER TABLE subscriptions DROP CONSTRAINT subscriptions_status_check;
ALTER TABLE subscriptions ADD CONSTRAINT subscriptions_status_check
    CHECK (status IN ('active', 'trialing', 'past_due', 'unpaid', 'canceled',
                      'incomplete', 'incomplete_expired', 'paused'));

ALTER TABLE subscriptions ADD COLUMN delinquent_since TIMESTAMPTZ;

CREATE FUNCTION subscriptions_derive_delinquent_since() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    previous TIMESTAMPTZ;
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.delinquent_since IS NOT NULL THEN
            RAISE EXCEPTION 'subscriptions.delinquent_since is derived from status and cannot be written'
                USING ERRCODE = 'check_violation';
        END IF;
    ELSE
        IF NEW.delinquent_since IS DISTINCT FROM OLD.delinquent_since THEN
            RAISE EXCEPTION 'subscriptions.delinquent_since is derived from status and cannot be written'
                USING ERRCODE = 'check_violation';
        END IF;
        previous := OLD.delinquent_since;
    END IF;
    IF NEW.status IN ('past_due', 'unpaid') THEN
        NEW.delinquent_since := COALESCE(previous, now());
    ELSE
        NEW.delinquent_since := NULL;
    END IF;
    RETURN NEW;
END
$$;

CREATE TRIGGER subscriptions_derive_delinquent_since
    BEFORE INSERT OR UPDATE ON subscriptions
    FOR EACH ROW EXECUTE FUNCTION subscriptions_derive_delinquent_since();

-- Rows already delinquent get the time of this migration, through the trigger.
-- subscriptions is under FORCE ROW LEVEL SECURITY and a migration has no tenant scope, so
-- the UPDATE would see no row and the CHECK below would fail on them. FORCE is lifted for
-- the backfill alone and restored before COMMIT, as in 000086; the DDL is transactional,
-- so no other session sees the table without it.
ALTER TABLE subscriptions NO FORCE ROW LEVEL SECURITY;
UPDATE subscriptions SET status = status WHERE status IN ('past_due', 'unpaid');
ALTER TABLE subscriptions FORCE ROW LEVEL SECURITY;

ALTER TABLE subscriptions ADD CONSTRAINT subscriptions_delinquent_since_check
    CHECK ((status IN ('past_due', 'unpaid')) = (delinquent_since IS NOT NULL));

CREATE FUNCTION subscriptions_notify_standing() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    -- On INSERT, OLD is NULL, so every column is distinct and the new row notifies.
    IF OLD.status IS DISTINCT FROM NEW.status OR OLD.plan IS DISTINCT FROM NEW.plan THEN
        PERFORM pg_notify('loop_runtime_billing_standing', NEW.account_id);
    END IF;
    RETURN NULL;
END
$$;

CREATE TRIGGER subscriptions_notify_standing
    AFTER INSERT OR UPDATE OF status, plan ON subscriptions
    FOR EACH ROW EXECUTE FUNCTION subscriptions_notify_standing();

COMMIT;
