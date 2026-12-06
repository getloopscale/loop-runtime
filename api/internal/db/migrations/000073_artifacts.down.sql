-- Puts shared reports back as migration 000072 created them, empty, and drops
-- the artifacts, their invites and their plan limit. Every artifact is lost;
-- its files stay in object storage under artifacts/.
--
-- CAUTION when running: the engine that serves /api/v1/artifacts fails every
-- artifact request without the tables. Roll the engine back with the schema.

BEGIN;

DELETE FROM plan_limits WHERE metric = 'artifacts';
DROP TABLE IF EXISTS artifact_invites;
DROP TABLE IF EXISTS artifacts;


CREATE TABLE IF NOT EXISTS reports (
    id           TEXT PRIMARY KEY CHECK (id ~ '^rpt-[0-9a-f]{16}$'),
    tenant_id    TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    author_id    TEXT NOT NULL,
    author_email TEXT NOT NULL DEFAULT '',
    title        TEXT NOT NULL CHECK (char_length(title) BETWEEN 1 AND 200),
    visibility   TEXT NOT NULL DEFAULT 'private'
                 CHECK (visibility IN ('private', 'invited', 'public')),
    version      INTEGER NOT NULL CHECK (version >= 1),
    size_bytes   BIGINT NOT NULL CHECK (size_bytes BETWEEN 0 AND 16777216),
    file_count   INTEGER NOT NULL CHECK (file_count BETWEEN 1 AND 500),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The author's list, most recently changed first.
CREATE INDEX IF NOT EXISTS idx_reports_author
    ON reports (tenant_id, author_id, updated_at DESC);

CREATE TABLE IF NOT EXISTS report_invites (
    report_id  TEXT NOT NULL REFERENCES reports(id) ON DELETE CASCADE,
    tenant_id  TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    email      TEXT NOT NULL CHECK (email = lower(email) AND email LIKE '%_@_%'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (report_id, email)
);

ALTER TABLE reports ENABLE ROW LEVEL SECURITY;
ALTER TABLE reports FORCE ROW LEVEL SECURITY;
ALTER TABLE report_invites ENABLE ROW LEVEL SECURITY;
ALTER TABLE report_invites FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS reports_tenant_isolation ON reports;
CREATE POLICY reports_tenant_isolation ON reports
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

DROP POLICY IF EXISTS report_invites_tenant_isolation ON report_invites;
CREATE POLICY report_invites_tenant_isolation ON report_invites
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- The cross-tenant read that opens a shared report. SELECT only: the worker
-- writes a report only within the tenant its connection is scoped to.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_worker') THEN
        EXECUTE 'DROP POLICY IF EXISTS reports_worker_cross_tenant ON reports';
        EXECUTE 'CREATE POLICY reports_worker_cross_tenant ON reports FOR SELECT TO loop_runtime_worker USING (true)';
        EXECUTE 'DROP POLICY IF EXISTS report_invites_worker_cross_tenant ON report_invites';
        EXECUTE 'CREATE POLICY report_invites_worker_cross_tenant ON report_invites FOR SELECT TO loop_runtime_worker USING (true)';
    END IF;
END
$$;

-- The verbs the engine's report queries run, which worker_role_grants_test.go
-- requires of loop_runtime_worker for every table it reads across tenants.
GRANT SELECT, INSERT, UPDATE, DELETE ON reports TO loop_runtime_worker;
GRANT SELECT, INSERT, DELETE ON report_invites TO loop_runtime_worker;

INSERT INTO plan_limits (plan, metric, hard_limit, soft_limit) VALUES
    ('starter',    'reports', 10,   NULL),
    ('pro',        'reports', 1000, NULL),
    ('team',       'reports', 1000, NULL),
    ('enterprise', 'reports', 1000, NULL)
ON CONFLICT (plan, metric) DO NOTHING;

COMMIT;
