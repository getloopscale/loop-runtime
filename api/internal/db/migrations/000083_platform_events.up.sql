-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- platform_events: the one outbox the console delivers webhooks from (getloopscale/loop-databases#18).
--
-- deploy_events (000051) becomes it in place, rows, grants and row security included, so the
-- two never exist side by side and no event waiting to be drained is lost. It now holds the
-- API's own deploy events and the events platform services post to POST /internal/v1/events
-- (loopdatabases: database.size_warning, database.read_only, database.blocked).
--
-- source is who wrote the event: loop-runtime-api for the deploy events, the caller's service
-- account for the route. An event is recorded once per source and idempotency key, so a
-- service that posts the same episode again after a timeout records nothing new, and two
-- services cannot collide on a key. The deploy event's transition id is its key.
--
-- project_id and deploy_id go: every deploy event carries both in its payload ("project",
-- "deploy_id"), which is what the console delivers, and no reader used the columns.

BEGIN;

ALTER TABLE deploy_events RENAME TO platform_events;
ALTER SEQUENCE deploy_events_id_seq RENAME TO platform_events_id_seq;
ALTER TABLE platform_events RENAME CONSTRAINT deploy_events_pkey TO platform_events_pkey;
ALTER TABLE platform_events RENAME CONSTRAINT deploy_events_payload_check TO platform_events_payload_check;
ALTER TABLE platform_events RENAME CONSTRAINT deploy_events_tenant_id_fkey TO platform_events_tenant_id_fkey;
ALTER INDEX idx_deploy_events_undrained RENAME TO idx_platform_events_undrained;

ALTER TABLE platform_events RENAME COLUMN transition_id TO idempotency_key;
ALTER TABLE platform_events ADD COLUMN source TEXT NOT NULL DEFAULT 'loop-runtime-api';
ALTER TABLE platform_events ALTER COLUMN source DROP DEFAULT;
ALTER TABLE platform_events ADD CONSTRAINT platform_events_source_check CHECK (length(source) BETWEEN 1 AND 253);
ALTER TABLE platform_events ADD CONSTRAINT platform_events_idempotency_key_check CHECK (length(idempotency_key) BETWEEN 1 AND 200);
ALTER TABLE platform_events DROP CONSTRAINT deploy_events_transition_id_key;
ALTER TABLE platform_events ADD CONSTRAINT platform_events_source_idempotency_key_key UNIQUE (source, idempotency_key);

ALTER TABLE platform_events DROP CONSTRAINT deploy_events_event_type_check;
ALTER TABLE platform_events ADD CONSTRAINT platform_events_event_type_check
    CHECK (event_type ~ '^[a-z][a-z_]*(\.[a-z][a-z_]*)+$');

ALTER TABLE platform_events DROP COLUMN project_id, DROP COLUMN deploy_id;

-- The policies of 000062 and 000063 follow the table; their names follow here. A database
-- without one of them (local development without loop_console) skips it.
DO $$
DECLARE
    p text;
BEGIN
    FOREACH p IN ARRAY ARRAY['tenant_isolation', 'worker_cross_tenant', 'cloud_cross_tenant'] LOOP
        IF EXISTS (SELECT 1 FROM pg_policy WHERE polrelid = 'platform_events'::regclass AND polname = 'deploy_events_' || p) THEN
            EXECUTE format('ALTER POLICY %I ON platform_events RENAME TO %I', 'deploy_events_' || p, 'platform_events_' || p);
        END IF;
    END LOOP;
END $$;

-- Expand and contract. The pods of the release before still use the old name while the
-- rollout runs, and a console rolled back alone uses it for longer. deploy_events stays as a
-- view of the deploy events, with the old columns, until a migration of a later release drops
-- it (migration_deploy_events_view_test.go sets the deadline):
--   * the console of the release before may read it but not lock or mark it: its drain fails
--     with 42501, marks nothing, and the new console delivers every event under the key it
--     knows. No event is lost, and none is delivered twice.
--   * the API of the release before may append its deploy events to it, which land in
--     platform_events as the new API writes them.
-- security_invoker: the reader's row security applies, as on the table, and not the owner's.
CREATE VIEW deploy_events WITH (security_invoker = true) AS
    SELECT id,
           idempotency_key AS transition_id,
           event_type,
           tenant_id,
           coalesce(payload->>'project', '') AS project_id,
           coalesce(payload->>'deploy_id', '') AS deploy_id,
           correlation_id,
           payload,
           occurred_at,
           drained_at
      FROM platform_events
     WHERE source = 'loop-runtime-api' AND event_type IN ('deploy.succeeded', 'deploy.failed');

CREATE FUNCTION deploy_events_append() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    INSERT INTO platform_events (source, idempotency_key, event_type, tenant_id, correlation_id, payload)
    VALUES ('loop-runtime-api', NEW.transition_id, NEW.event_type, NEW.tenant_id, NEW.correlation_id, NEW.payload);
    RETURN NEW;
END
$$;

CREATE TRIGGER deploy_events_append INSTEAD OF INSERT ON deploy_events
    FOR EACH ROW EXECUTE FUNCTION deploy_events_append();

-- The default privileges of the owner grant every role all of it; each gets only its old use.
DO $$
DECLARE
    r text;
BEGIN
    REVOKE ALL ON deploy_events FROM PUBLIC;
    FOREACH r IN ARRAY ARRAY['loop_runtime_api', 'loop_runtime_worker', 'loop_console'] LOOP
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r) THEN
            EXECUTE format('REVOKE ALL ON deploy_events FROM %I', r);
            IF r = 'loop_console' THEN
                EXECUTE format('GRANT SELECT ON deploy_events TO %I', r);
            ELSE
                EXECUTE format('GRANT SELECT, INSERT ON deploy_events TO %I', r);
            END IF;
        END IF;
    END LOOP;
END $$;

COMMIT;
