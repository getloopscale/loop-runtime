-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- source_archives: the archive each source a tenant can build from resolves to.
--
-- A build names its source by a reference: the commit of a GitHub push or preview, or
-- the "ch-<digest>" id an upload answers with. The build itself downloads a canonical
-- tar.gz named by the SHA-256 of its bytes (api/internal/sourcearchive), and checks that
-- digest and size before it extracts a file. This table is where the reference becomes
-- the digest and the size, so an upload, a push, a preview, a redeploy and a recovered
-- build all hand the build the same verified object, with no Git anywhere.
--
-- A reference maps to one archive for good: the same commit packs to the same digest,
-- and a different digest for a recorded reference is refused (integrity, not update).
-- commit_sha is provenance only, empty for an upload made outside a Git work tree.

BEGIN;

CREATE TABLE source_archives (
    tenant_id   TEXT        NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    source_ref  TEXT        NOT NULL CHECK (source_ref <> ''),
    digest      TEXT        NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$'),
    size_bytes  BIGINT      NOT NULL CHECK (size_bytes > 0),
    origin      TEXT        NOT NULL CHECK (origin IN ('upload', 'github')),
    commit_sha  TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, source_ref)
);

ALTER TABLE source_archives ENABLE ROW LEVEL SECURITY;
ALTER TABLE source_archives FORCE ROW LEVEL SECURITY;

CREATE POLICY source_archives_tenant_isolation ON source_archives
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- A GitHub push and a preview stage and resolve their archive from the webhook path,
-- which may run on the worker pool, as the builds they submit do.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_worker') THEN
        EXECUTE 'CREATE POLICY source_archives_worker_cross_tenant ON source_archives TO loop_runtime_worker USING (true) WITH CHECK (true)';
    END IF;
END
$$;

-- The verbs the engine's source archive queries run, which worker_role_grants_test.go
-- derives from the code.
GRANT SELECT, INSERT, UPDATE ON source_archives TO loop_runtime_worker;

COMMIT;
