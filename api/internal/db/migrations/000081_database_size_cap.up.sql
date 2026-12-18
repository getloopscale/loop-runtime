-- The size cap of a customer database, in MiB as pg_database_size reports it
-- (getloopscale/loop-databases#18). loopdatabases reads it from
-- /internal/v1/tenants/{tenantID}/plan-limits, warns at 80% and 100%, and
-- makes the database read only past it until it is back under the cap or the
-- plan grows.
--
-- Every plan has a finite cap, enterprise included: the databases of a tenant
-- cluster share one volume, and PostgreSQL has no per-database limit of its
-- own. The ceiling is that volume (measured 2026-12-17):
--   - tenant-postgres-1 has a 5 GiB volume on preprod (tenantPostgres.storage
--     in environments/preprod.yaml);
--   - its WAL may grow to max_wal_size (1 GB) plus wal_keep_size (512 MB), the
--     CloudNativePG defaults read on staging's tenant cluster (SHOW), with
--     561 MiB in pg_wal at the time;
--   - the cluster's template and catalogs take 8 MiB;
--   - so about 3.4 GiB hold customer data, and the enterprise cap is 3 GiB.
-- Starter, pro and team against published plans (read 2026-12-17):
--   - Neon Free: 1 GB per project, writes blocked past it (neon.com/pricing);
--   - Supabase Free: 500 MB database size, read only at 95% of its disk;
--     Pro and Team: 8 GB disk included (supabase.com/pricing,
--     supabase.com/docs/guides/platform/database-size);
--   - Render free Postgres: 1 GB fixed (render.com/docs/free).
-- Starter takes 512 MiB, between Supabase's 500 MB and Neon's and Render's
-- 1 GB. Pro (1 GiB) and team (2 GiB) stay under the enterprise cap, so the
-- caps grow with the plan, and below the 8 GB paid tiers above, because the
-- volume is the bound. A larger tenant volume raises them all.
BEGIN;

INSERT INTO plan_limits (plan, metric, hard_limit, soft_limit) VALUES
    ('starter',    'database_size_mb',  512, NULL),
    ('pro',        'database_size_mb', 1024, NULL),
    ('team',       'database_size_mb', 2048, NULL),
    ('enterprise', 'database_size_mb', 3072, NULL)
ON CONFLICT (plan, metric) DO NOTHING;

COMMIT;
