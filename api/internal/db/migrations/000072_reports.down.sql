-- Drops shared reports, their invites and their plan limit. The reports and
-- every invite are lost; their files stay in object storage under reports/.
--
-- CAUTION when running: the engine that serves /api/v1/reports fails every
-- report request without the tables. Roll the engine back with the schema.

BEGIN;

DELETE FROM plan_limits WHERE metric = 'reports';
DROP TABLE IF EXISTS report_invites;
DROP TABLE IF EXISTS reports;

COMMIT;
