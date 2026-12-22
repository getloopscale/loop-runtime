-- A limit granted to one Account above its plan (getloopscale/loop-console#879).
--
-- plan_limits is keyed by plan, so every Account on a plan gets the same caps.
-- Early access gives the Accounts of a wave higher caps than their plan without
-- moving them to another plan, which would also change their price and every
-- other limit. An override names one metric of one Account.
--
-- The effective limit is the larger of the plan's hard limit and the active
-- override: an override never lowers a plan and never caps an unlimited (NULL)
-- one. An override past expires_at counts as absent. The engine applies it in
-- PlanLimiter (pkg/enforcement, every plan check) and in the plan-limits route;
-- loop-console applies it to the team count and the billing page.
--
-- metric accepts the four metrics both services are tested to read. Each keeps
-- the scope the engine counts it in: tenants and projects per Account,
-- environments per project without production, seats per tenant. Widening the
-- list needs the reader of the new metric first (getloopscale/loop-runtime#718).
--
-- source says why the override exists: `wave:<name>` for an early access wave
-- (the wave label of early_access_grants) or `operator` for one granted by hand.
--
-- Like accounts and account_members the table has no tenant_id and no row level
-- security: an Account sits above the tenant boundary. loop-console writes it;
-- the engine reads it on the cross-tenant pool (store.PlanLimitsStore).

BEGIN;

CREATE TABLE IF NOT EXISTS account_limit_overrides (
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    metric     TEXT NOT NULL CHECK (metric IN ('tenants', 'projects', 'environments', 'seats')),
    hard_limit INTEGER NOT NULL CHECK (hard_limit > 0),
    reason     TEXT NOT NULL CHECK (length(btrim(reason)) BETWEEN 1 AND 500),
    source     TEXT NOT NULL CHECK (source ~ '^(operator|wave:[a-z0-9][a-z0-9-]{0,62})$'),
    granted_by TEXT NOT NULL CHECK (length(btrim(granted_by)) BETWEEN 1 AND 200),
    granted_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ CHECK (expires_at IS NULL OR expires_at > granted_at),
    PRIMARY KEY (account_id, metric)
);

-- Least privilege, as 000092 does for the delivery tables: the default
-- privileges of 000062 (and of the test roles) would give the request role and
-- the worker write access to a table without row level security. Only
-- loop_console writes; the worker only reads; the request role gets nothing.
REVOKE ALL ON account_limit_overrides FROM PUBLIC;
REVOKE ALL ON account_limit_overrides FROM loop_runtime_worker;
GRANT SELECT ON account_limit_overrides TO loop_runtime_worker;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'REVOKE ALL ON account_limit_overrides FROM loop_console';
        EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON account_limit_overrides TO loop_console';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'REVOKE ALL ON account_limit_overrides FROM loop_runtime_api';
    END IF;
END
$$;

COMMIT;
