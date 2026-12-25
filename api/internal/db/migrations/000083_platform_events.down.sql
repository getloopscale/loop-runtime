-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Back to deploy_events. Events that are not deploy events have no place there and are
-- deleted; the deploy events get project_id and deploy_id back from their payload.

BEGIN;

DROP VIEW IF EXISTS deploy_events;
DROP FUNCTION IF EXISTS deploy_events_append();

-- The owner runs this migration, and FORCE ROW LEVEL SECURITY (000062) would hide every row
-- from it: the DELETE and UPDATE below would touch nothing. Lifted for this transaction only.
ALTER TABLE platform_events NO FORCE ROW LEVEL SECURITY;

DELETE FROM platform_events WHERE source <> 'loop-runtime-api' OR event_type NOT IN ('deploy.succeeded', 'deploy.failed');

DO $$
DECLARE
    p text;
BEGIN
    FOREACH p IN ARRAY ARRAY['tenant_isolation', 'worker_cross_tenant', 'cloud_cross_tenant'] LOOP
        IF EXISTS (SELECT 1 FROM pg_policy WHERE polrelid = 'platform_events'::regclass AND polname = 'platform_events_' || p) THEN
            EXECUTE format('ALTER POLICY %I ON platform_events RENAME TO %I', 'platform_events_' || p, 'deploy_events_' || p);
        END IF;
    END LOOP;
END $$;

ALTER TABLE platform_events ADD COLUMN project_id TEXT, ADD COLUMN deploy_id TEXT;
UPDATE platform_events SET project_id = coalesce(payload->>'project', ''), deploy_id = coalesce(payload->>'deploy_id', '');
ALTER TABLE platform_events ALTER COLUMN project_id SET NOT NULL, ALTER COLUMN deploy_id SET NOT NULL;

ALTER TABLE platform_events DROP CONSTRAINT platform_events_event_type_check;
ALTER TABLE platform_events ADD CONSTRAINT deploy_events_event_type_check CHECK (event_type IN ('deploy.succeeded', 'deploy.failed'));
ALTER TABLE platform_events DROP CONSTRAINT platform_events_source_idempotency_key_key;
ALTER TABLE platform_events DROP CONSTRAINT platform_events_idempotency_key_check;
ALTER TABLE platform_events DROP CONSTRAINT platform_events_source_check;
ALTER TABLE platform_events DROP COLUMN source;
ALTER TABLE platform_events RENAME COLUMN idempotency_key TO transition_id;
ALTER TABLE platform_events ADD CONSTRAINT deploy_events_transition_id_key UNIQUE (transition_id);

ALTER INDEX idx_platform_events_undrained RENAME TO idx_deploy_events_undrained;
ALTER TABLE platform_events RENAME CONSTRAINT platform_events_tenant_id_fkey TO deploy_events_tenant_id_fkey;
ALTER TABLE platform_events RENAME CONSTRAINT platform_events_payload_check TO deploy_events_payload_check;
ALTER TABLE platform_events RENAME CONSTRAINT platform_events_pkey TO deploy_events_pkey;
ALTER SEQUENCE platform_events_id_seq RENAME TO deploy_events_id_seq;
ALTER TABLE platform_events RENAME TO deploy_events;
ALTER TABLE deploy_events FORCE ROW LEVEL SECURITY;

COMMIT;
