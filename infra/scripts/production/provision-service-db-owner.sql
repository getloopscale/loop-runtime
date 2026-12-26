-- Give a service that keeps its state on the platform database instance (Kratos, Hydra, Gitea)
-- a login role of its own and make it the owner of its database (#807).
--
-- RDS manages the master user's password and rotates it every 7 days. A running pod keeps
-- the password it read at start, so a service connected as the master user fails on its
-- first new connection after a rotation. A role created here has a password from the
-- platform secret, which nothing rotates under the running pods.
--
-- Runs as the master user, connected to the service's database, after database-bootstrap
-- created it. Hands the service role the database and every object the master user
-- created in it (tables with their indexes and owned sequences, views, materialized views,
-- standalone sequences, functions, enum and domain types, schemas), so the service's own
-- migrations keep running on a database the master user set up. Objects in other databases
-- are never touched.
--
-- Idempotent: the role is created once, its posture and password are re-asserted on every
-- run, and an object already owned by the role is left alone. Variables:
--   service_role      the role to create, e.g. ory_kratos
--   service_password  its password, quoted with format(%L), never on a command line

\set ON_ERROR_STOP on

SELECT format('CREATE ROLE %I LOGIN PASSWORD %L', :'service_role', :'service_password')
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = :'service_role') \gexec

-- RDS's master user is not a superuser and may not name SUPERUSER or BYPASSRLS in ALTER
-- ROLE, so the posture is checked rather than forced (see provision-db-roles.sql).
SELECT 'DO $d$ BEGIN IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = ' || quote_literal(:'service_role')
    || ' AND (rolsuper OR rolbypassrls)) THEN RAISE EXCEPTION ''role % is a superuser or bypasses row security;'
    || ' a superuser must run ALTER ROLE ... NOSUPERUSER NOBYPASSRLS on it'', ' || quote_literal(:'service_role')
    || '; END IF; END $d$' \gexec

SELECT format('ALTER ROLE %I LOGIN NOCREATEDB NOCREATEROLE PASSWORD %L', :'service_role', :'service_password') \gexec

-- Postgres 16 lets a role hand an object to another role only if it may SET ROLE to it. The
-- master user created the service role, so it holds ADMIN on it and may grant itself SET
-- (without INHERIT: it does not take on the role's privileges).
SELECT format('GRANT %I TO %I WITH INHERIT FALSE, SET TRUE', :'service_role', current_user)
WHERE NOT pg_has_role(current_user, :'service_role', 'SET') \gexec

-- Handing a relation, routine or type to a role needs that role to hold CREATE on its schema.
-- public belongs to pg_database_owner, which resolves to the master user until the database
-- changes hands at the end, so the service role gets CREATE there explicitly.
SELECT format('GRANT USAGE, CREATE ON SCHEMA %I TO %I', n.nspname, :'service_role')
FROM pg_namespace n
WHERE n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\_%'
  AND NOT has_schema_privilege(:'service_role', n.oid, 'CREATE') \gexec

-- Relations. ALTER TABLE carries the table's indexes and the sequences its columns own;
-- a sequence owned by a column is skipped here for that reason.
SELECT format('ALTER %s %I.%I OWNER TO %I',
         CASE c.relkind WHEN 'r' THEN 'TABLE' WHEN 'p' THEN 'TABLE' WHEN 'f' THEN 'FOREIGN TABLE'
                        WHEN 'v' THEN 'VIEW' WHEN 'm' THEN 'MATERIALIZED VIEW' WHEN 'S' THEN 'SEQUENCE' END,
         n.nspname, c.relname, :'service_role')
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relowner = (SELECT oid FROM pg_roles WHERE rolname = current_user)
  AND c.relkind IN ('r', 'p', 'f', 'v', 'm', 'S')
  AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\_%'
  AND NOT (c.relkind = 'S' AND EXISTS (SELECT 1 FROM pg_depend d
           WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype IN ('a', 'i')))
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e') \gexec

-- Functions and procedures.
SELECT format('ALTER ROUTINE %s OWNER TO %I', p.oid::regprocedure, :'service_role')
FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
WHERE p.proowner = (SELECT oid FROM pg_roles WHERE rolname = current_user)
  AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\_%'
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e') \gexec

-- Enum and domain types (a table's row type and array types follow their owner).
SELECT format('ALTER %s %s OWNER TO %I', CASE t.typtype WHEN 'd' THEN 'DOMAIN' ELSE 'TYPE' END, t.oid::regtype, :'service_role')
FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
WHERE t.typowner = (SELECT oid FROM pg_roles WHERE rolname = current_user)
  AND t.typtype IN ('e', 'd')
  AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\_%'
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_type'::regclass AND d.objid = t.oid AND d.deptype = 'e') \gexec

-- Schemas the master user created, after the objects in them: once a schema changes hands the
-- master user can no longer reach into it. public belongs to pg_database_owner.
SELECT format('ALTER SCHEMA %I OWNER TO %I', n.nspname, :'service_role')
FROM pg_namespace n
WHERE n.nspowner = (SELECT oid FROM pg_roles WHERE rolname = current_user)
  AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\_%'
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_namespace'::regclass AND d.objid = n.oid AND d.deptype = 'e') \gexec

-- The database last: handing over a schema needs CREATE on the database, which the master
-- user loses once it no longer owns it.
SELECT format('ALTER DATABASE %I OWNER TO %I', current_database(), :'service_role')
FROM pg_database
WHERE datname = current_database() AND datdba <> (SELECT oid FROM pg_roles WHERE rolname = :'service_role') \gexec
