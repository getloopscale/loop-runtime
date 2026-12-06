-- The $50 launch credit for waiting-list sign ups (getloopscale/loop-console#744).
--
-- waitlist_email_hashes holds the hex SHA-256 of each waiting-list address,
-- trimmed and lowercased, imported by an operator with
-- `cloud-api import-waitlist-hashes`. The list itself lives with the website
-- and is never copied here: a hash is enough to recognise an account's email.
--
-- launch_credit_grants is one row per account that gets the credit, ever.
-- The primary key keeps one grant per account and the unique hash keeps one
-- per listed address, so deleting an account and signing up again does not
-- earn a second credit. There is no foreign key to accounts on purpose: the
-- record of a grant outlives the account.
--
-- A grant is pending until loop-console credits the Stripe customer balance
-- (a balance transaction of -amount_minor), then granted until expires_at,
-- then expired with removed_minor, the part of the credit the invoices had not
-- used. loop-console's daily job moves the rows, locking them with FOR UPDATE
-- SKIP LOCKED so replicas do not process the same grant.
--
-- Neither table has a tenant_id or row level security: both are read and
-- written only by loop-console, across accounts, like accounts and users.

BEGIN;

CREATE TABLE IF NOT EXISTS waitlist_email_hashes (
    email_sha256 TEXT PRIMARY KEY CHECK (email_sha256 ~ '^[0-9a-f]{64}$'),
    imported_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS launch_credit_grants (
    account_id            TEXT PRIMARY KEY,
    tenant_id             TEXT NOT NULL,
    email_sha256          TEXT NOT NULL UNIQUE CHECK (email_sha256 ~ '^[0-9a-f]{64}$'),
    status                TEXT NOT NULL DEFAULT 'pending'
                          CHECK (status IN ('pending', 'granted', 'expired')),
    amount_minor          BIGINT NOT NULL CHECK (amount_minor > 0),
    currency              TEXT NOT NULL CHECK (currency ~ '^[a-z]{3}$'),
    stripe_customer_id    TEXT,
    grant_transaction_id  TEXT,
    granted_at            TIMESTAMPTZ,
    expires_at            TIMESTAMPTZ,
    expiry_transaction_id TEXT,
    expired_at            TIMESTAMPTZ,
    removed_minor         BIGINT CHECK (removed_minor >= 0 AND removed_minor <= amount_minor),
    attempts              INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error            TEXT,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (status = 'pending' OR (stripe_customer_id IS NOT NULL AND granted_at IS NOT NULL AND expires_at IS NOT NULL)),
    CHECK (status <> 'expired' OR (expired_at IS NOT NULL AND removed_minor IS NOT NULL))
);

-- The daily job's two scans: pending grants, and granted ones past expiry.
CREATE INDEX IF NOT EXISTS idx_launch_credit_grants_pending
    ON launch_credit_grants (created_at) WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_launch_credit_grants_due
    ON launch_credit_grants (expires_at) WHERE status = 'granted';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'GRANT SELECT, INSERT ON waitlist_email_hashes TO loop_console';
        EXECUTE 'GRANT SELECT, INSERT, UPDATE ON launch_credit_grants TO loop_console';
    END IF;
END
$$;

COMMIT;
