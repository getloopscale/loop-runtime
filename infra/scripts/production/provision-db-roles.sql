-- Provision the non-owner roles loop-runtime-api (#396) and loop-console (#438) connect as.
--
-- loop-console refuses to serve as a role holding an unnamed cross-tenant privilege
-- (superuser, BYPASSRLS, table owner), so it connects as `loop_console`. Migration
-- 000063 creates that role WITH PASSWORD NULL and gives it its named policies;
-- creating it here first, with a password, is what lets anything log in as it.
--
-- loop-runtime-api refuses to serve requests over a pool that can bypass RLS
-- (db.AssertRequestPoolIsolated), so its request pool connects as `loop_runtime_api` and
-- its cross-tenant background loops as `loop_runtime_worker`. No migration creates
-- `loop_runtime_api` (000062 only grants to it when it exists), and 000023 creates
-- `loop_runtime_worker` WITH PASSWORD NULL — so on an in-cluster Postgres nothing could
-- log in as either. A managed database gets them from its provider instead.
--
-- Runs as the database's owner, BEFORE the migrations: 000062 and 000068 grant
-- to these roles only if they already exist when they run.
--
-- Idempotent. Passwords arrive as psql variables (`-v api_password=…`), never on a
-- command line, and are quoted by format(%L).
--
-- Invoked by `task db:roles`.

\set ON_ERROR_STOP on

SELECT format('CREATE ROLE loop_runtime_api LOGIN PASSWORD %L', :'api_password')
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') \gexec

SELECT format('CREATE ROLE loop_runtime_worker LOGIN PASSWORD %L', :'worker_password')
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_worker') \gexec

-- Re-asserted on every run, so a role created earlier by hand or by a test
-- fixture converges to the posture the API checks at boot.
SELECT format('CREATE ROLE loop_console LOGIN PASSWORD %L', :'cloud_password')
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') \gexec

-- A managed database's master user (RDS) is not a superuser, and Postgres lets only a
-- superuser name SUPERUSER or BYPASSRLS in ALTER ROLE, even to turn them off. A role created
-- here never has them, so the SQL checks for them instead and stops on a role that does.
DO $$
DECLARE
  unsafe text;
BEGIN
  SELECT string_agg(rolname, ', ' ORDER BY rolname) INTO unsafe FROM pg_roles
  WHERE rolname IN ('loop_runtime_api', 'loop_runtime_worker', 'loop_console') AND (rolsuper OR rolbypassrls);
  IF unsafe IS NOT NULL THEN
    RAISE EXCEPTION 'roles % are superusers or bypass row security; a superuser must run ALTER ROLE ... NOSUPERUSER NOBYPASSRLS on them', unsafe;
  END IF;
END
$$;

SELECT format('ALTER ROLE loop_runtime_api LOGIN NOCREATEROLE PASSWORD %L', :'api_password') \gexec
SELECT format('ALTER ROLE loop_runtime_worker LOGIN NOCREATEROLE PASSWORD %L', :'worker_password') \gexec

SELECT format('ALTER ROLE loop_console LOGIN NOCREATEROLE PASSWORD %L', :'cloud_password') \gexec

-- Postgres lets only a role with CREATEDB name the attribute in ALTER ROLE, even to turn it
-- off, and prod-host's CloudNativePG owner has CREATEROLE alone. So NOCREATEDB is said only
-- to a role that holds CREATEDB, where the owner must hold it too and fails loudly otherwise.
SELECT format('ALTER ROLE %I NOCREATEDB', rolname) FROM pg_roles
WHERE rolname IN ('loop_runtime_api', 'loop_runtime_worker', 'loop_console') AND rolcreatedb \gexec
SELECT format('GRANT CONNECT ON DATABASE %I TO loop_runtime_api, loop_runtime_worker, loop_console', current_database()) \gexec
