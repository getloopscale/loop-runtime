-- Drops the Account roles and the tenants cap. Who is admin or member of
-- which Account is lost; the owner of each Account stays in
-- accounts.owner_id, so running the up migration again restores the owners.
--
-- CAUTION when running: turn team creation off in loop-console first
-- (TEAM_CREATION_ENABLED=false), or POST /v1/account/teams answers 500 on the
-- missing table.

BEGIN;

DELETE FROM plan_limits WHERE metric = 'tenants';
DROP TRIGGER IF EXISTS accounts_add_owner_member ON accounts;
DROP FUNCTION IF EXISTS account_members_add_owner();
DROP TABLE IF EXISTS account_members;

COMMIT;
