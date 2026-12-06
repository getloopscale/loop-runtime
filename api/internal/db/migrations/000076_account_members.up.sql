-- The roles people hold on an Account, and the cap on the tenants an Account
-- may own (getloopscale/loop-console#487).
--
-- ADR loop-console/docs/adr/2026-12-05-tenant-data-placement-and-accounts.md,
-- Phase 1. An Account (who pays) owns 1..N tenants (the product's "teams").
-- Until now the only Account authority was the tenant role in tenant_members.
-- account_members holds the Account roles: owner, admin and member. The owner
-- and the admins of an Account may create a tenant under it (loop-console,
-- POST /v1/account/teams). Billing keeps the tenant owner gate until Phase 3.
--
-- One Account per user stays (ADR decision 5): accounts keeps UNIQUE
-- (owner_id), and a partial unique index lets a user hold the owner role on
-- one Account only. A user may still be admin or member of other Accounts.
-- Every Account has exactly one owner row, the user in accounts.owner_id.
--
-- Backfill: each existing Account's owner_id becomes its owner member, so the
-- invariant holds the moment the table exists. ON CONFLICT DO NOTHING keeps
-- the statement safe to run again.
--
-- plan_limits gains the `tenants` metric (ADR decision 3): Starter 1, Pro 3,
-- Team 10, counted per Account. Enterprise gets no row on purpose: its limit
-- is still open in the ADR, and a missing row is the sentinel every plan
-- limit check denies on.
--
-- New Accounts get their owner row from a trigger on accounts, not from each
-- writer. Two services create Accounts (loop-console signup and the engine's
-- POST /internal/bootstrap) and they deploy separately: a trigger keeps the
-- invariant from the moment this migration runs, whatever build of either is
-- live. The trigger runs as the role that inserts the Account.
--
-- Like accounts, the table has no tenant_id and no row level security: an
-- Account sits above the tenant boundary. loop-console reads and writes it;
-- the engine never queries it.

BEGIN;

CREATE TABLE IF NOT EXISTS account_members (
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role       TEXT NOT NULL CHECK (role IN ('owner', 'admin', 'member')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (account_id, user_id)
);

-- One owner per Account, and one owned Account per user.
CREATE UNIQUE INDEX IF NOT EXISTS account_members_one_owner_per_account
    ON account_members (account_id) WHERE role = 'owner';
CREATE UNIQUE INDEX IF NOT EXISTS account_members_one_owned_account_per_user
    ON account_members (user_id) WHERE role = 'owner';
-- "Which Accounts does this user hold a role on", the lookup of the console.
CREATE INDEX IF NOT EXISTS idx_account_members_user_id ON account_members (user_id);

INSERT INTO account_members (account_id, user_id, role, created_at, updated_at)
SELECT id, owner_id, 'owner', created_at, now()
  FROM accounts
ON CONFLICT DO NOTHING;

CREATE OR REPLACE FUNCTION account_members_add_owner() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO account_members (account_id, user_id, role, created_at, updated_at)
    VALUES (NEW.id, NEW.owner_id, 'owner', NEW.created_at, now())
    ON CONFLICT DO NOTHING;
    RETURN NEW;
END
$$;

DROP TRIGGER IF EXISTS accounts_add_owner_member ON accounts;
CREATE TRIGGER accounts_add_owner_member
    AFTER INSERT ON accounts
    FOR EACH ROW EXECUTE FUNCTION account_members_add_owner();

INSERT INTO plan_limits (plan, metric, hard_limit, soft_limit) VALUES
    ('starter', 'tenants', 1, NULL),
    ('pro', 'tenants', 3, NULL),
    ('team', 'tenants', 10, NULL)
ON CONFLICT (plan, metric) DO UPDATE SET hard_limit = EXCLUDED.hard_limit;

-- 000063 gives loop_console default privileges on new tables; the explicit
-- grant keeps the access readable here and holds where the migrator is not
-- the role that ran 000063. The worker inserts Accounts on bootstrap
-- (bootstrap.sql InsertBootstrapAccount), so the trigger inserts the owner
-- row as loop_runtime_worker: INSERT is the one verb it needs.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON account_members TO loop_console';
    END IF;
END
$$;
GRANT INSERT ON account_members TO loop_runtime_worker;

COMMIT;
