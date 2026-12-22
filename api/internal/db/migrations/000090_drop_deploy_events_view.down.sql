-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Restores the deploy_events view of 000083 over platform_events, with its insert trigger and
-- grants.

BEGIN;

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
