-- Shared reports are renamed artifacts: the tables, the id prefix (art-), the
-- plan metric and the object storage prefix (artifacts/). The feature had not
-- shipped in a release, so nothing is carried over: the reports, their invites
-- and their plan limit are dropped, and the files left under reports/ in object
-- storage are not read again.
--
-- An artifact is a static page and the files it reads, published by one user
-- and opened in a sandbox on a host of its own.
--
-- An artifact belongs to its tenant and to the user who published it. Who may
-- open it is its visibility:
--
--   private  the author alone, not even the author's teammates
--   invited  the author and whoever signs in with an email in artifact_invites,
--            in any tenant; nothing is sent to the address
--   public   anyone with the link
--
-- The files live in object storage under artifacts/{tenant}/{artifact}/v{version}/;
-- version is the one the link opens. A new version replaces the previous one.
--
-- Opening an artifact shared with someone outside the tenant reads it across
-- tenants, on the worker pool: the named policies below let loop_runtime_worker
-- read both tables, and nothing else crosses tenants. Every other query runs on
-- the request pool, scoped to the caller's tenant.
--
-- The plan limits the artifacts a tenant keeps: 10 on starter, 1000 on the paid
-- plans.
--
-- @see api/internal/db/queries/artifacts.sql

BEGIN;

DELETE FROM plan_limits WHERE metric = 'reports';
DROP TABLE IF EXISTS report_invites;
DROP TABLE IF EXISTS reports;


CREATE TABLE IF NOT EXISTS artifacts (
    id           TEXT PRIMARY KEY CHECK (id ~ '^art-[0-9a-f]{16}$'),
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
CREATE INDEX IF NOT EXISTS idx_artifacts_author
    ON artifacts (tenant_id, author_id, updated_at DESC);

CREATE TABLE IF NOT EXISTS artifact_invites (
    artifact_id  TEXT NOT NULL REFERENCES artifacts(id) ON DELETE CASCADE,
    tenant_id  TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    email      TEXT NOT NULL CHECK (email = lower(email) AND email LIKE '%_@_%'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (artifact_id, email)
);

ALTER TABLE artifacts ENABLE ROW LEVEL SECURITY;
ALTER TABLE artifacts FORCE ROW LEVEL SECURITY;
ALTER TABLE artifact_invites ENABLE ROW LEVEL SECURITY;
ALTER TABLE artifact_invites FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS artifacts_tenant_isolation ON artifacts;
CREATE POLICY artifacts_tenant_isolation ON artifacts
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

DROP POLICY IF EXISTS artifact_invites_tenant_isolation ON artifact_invites;
CREATE POLICY artifact_invites_tenant_isolation ON artifact_invites
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- The cross-tenant read that opens a shared artifact. SELECT only: the worker
-- writes an artifact only within the tenant its connection is scoped to.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_worker') THEN
        EXECUTE 'DROP POLICY IF EXISTS artifacts_worker_cross_tenant ON artifacts';
        EXECUTE 'CREATE POLICY artifacts_worker_cross_tenant ON artifacts FOR SELECT TO loop_runtime_worker USING (true)';
        EXECUTE 'DROP POLICY IF EXISTS artifact_invites_worker_cross_tenant ON artifact_invites';
        EXECUTE 'CREATE POLICY artifact_invites_worker_cross_tenant ON artifact_invites FOR SELECT TO loop_runtime_worker USING (true)';
    END IF;
END
$$;

-- The verbs the engine's artifact queries run, which worker_role_grants_test.go
-- requires of loop_runtime_worker for every table it reads across tenants.
GRANT SELECT, INSERT, UPDATE, DELETE ON artifacts TO loop_runtime_worker;
GRANT SELECT, INSERT, DELETE ON artifact_invites TO loop_runtime_worker;

INSERT INTO plan_limits (plan, metric, hard_limit, soft_limit) VALUES
    ('starter',    'artifacts', 10,   NULL),
    ('pro',        'artifacts', 1000, NULL),
    ('team',       'artifacts', 1000, NULL),
    ('enterprise', 'artifacts', 1000, NULL)
ON CONFLICT (plan, metric) DO NOTHING;

COMMIT;
