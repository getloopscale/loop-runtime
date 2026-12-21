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
--
-- Archives are collected by reference, never by age alone (sourcearchive.Collector): an
-- archive stays while a build references one of its source references, or while one of
-- them was recorded or resolved within the grace window (last_used_at). The bucket that
-- holds them has no expiry rule, so a retained build can be redeployed however old it is.
--
-- A reference is written before its object and is not resolvable (ready = false) until
-- the object is stored: a failed or interrupted upload leaves nothing a build can name,
-- and the pending row keeps the collector away from the object while it is uploaded.
-- Publishing, resolving and collecting one archive take the same transaction-scoped
-- advisory lock on (tenant, digest).

BEGIN;

CREATE TABLE source_archives (
    tenant_id   TEXT        NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    source_ref  TEXT        NOT NULL CHECK (source_ref <> ''),
    digest      TEXT        NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$'),
    size_bytes  BIGINT      NOT NULL CHECK (size_bytes > 0),
    origin      TEXT        NOT NULL CHECK (origin IN ('upload', 'github')),
    commit_sha  TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    ready       BOOLEAN     NOT NULL DEFAULT false,
    PRIMARY KEY (tenant_id, source_ref)
);

-- The collector looks up, for each archive, whether a build still names it.
CREATE INDEX idx_builds_tenant_commit ON builds (tenant_id, commit_sha);
CREATE INDEX idx_source_archives_digest ON source_archives (tenant_id, digest);

ALTER TABLE source_archives ENABLE ROW LEVEL SECURITY;
ALTER TABLE source_archives FORCE ROW LEVEL SECURITY;

CREATE POLICY source_archives_tenant_isolation ON source_archives
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- A GitHub push and a preview stage and resolve their archive from the webhook path,
-- which may run on the worker pool, as the builds they submit do; the collector runs
-- there too, across tenants.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_worker') THEN
        EXECUTE 'CREATE POLICY source_archives_worker_cross_tenant ON source_archives TO loop_runtime_worker USING (true) WITH CHECK (true)';
    END IF;
END
$$;

-- source_uploads: where each upload came from. An upload's reference is the digest of its
-- tree ("ch-<digest>"), so two uploads of one tree from two commits share a reference;
-- the commit each was made from, and whether its work tree had changes the commit does
-- not hold, belong to the upload, not to the archive. Provenance only: nothing resolves
-- or builds through it, and an upload from outside a Git work tree has no commit.
CREATE TABLE source_uploads (
    id            BIGSERIAL   PRIMARY KEY,
    tenant_id     TEXT        NOT NULL,
    source_ref    TEXT        NOT NULL,
    commit_sha    TEXT        NOT NULL DEFAULT '' CHECK (commit_sha = '' OR commit_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    tree_modified BOOLEAN     NOT NULL DEFAULT false,
    uploaded_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    FOREIGN KEY (tenant_id, source_ref) REFERENCES source_archives (tenant_id, source_ref) ON DELETE CASCADE
);

CREATE INDEX idx_source_uploads_ref ON source_uploads (tenant_id, source_ref, uploaded_at DESC);

ALTER TABLE source_uploads ENABLE ROW LEVEL SECURITY;
ALTER TABLE source_uploads FORCE ROW LEVEL SECURITY;

CREATE POLICY source_uploads_tenant_isolation ON source_uploads
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_worker') THEN
        EXECUTE 'CREATE POLICY source_uploads_worker_cross_tenant ON source_uploads TO loop_runtime_worker USING (true) WITH CHECK (true)';
    END IF;
END
$$;

-- source_archive_deletions: the archives whose object is to be removed. The collector
-- deletes an archive's references and queues its removal in one transaction, then removes
-- the object and the queue row in another, both under the archive's lock: a crash or a
-- failed removal leaves the row, and the next run removes the object again (removing a
-- missing object succeeds). Deleting a tenant queues all of its archives in the eviction
-- transaction. No foreign key to tenants: the queue outlives the tenant it empties.
--
-- A publish writes a row too, before it stores its object, due once the publish's
-- window has passed (not_before), and deletes it when it confirms the reference: a
-- publish whose reference was deleted meanwhile (its tenant went) or that never finished
-- leaves a removal of whatever it stored. The collector takes only due rows.
CREATE TABLE source_archive_deletions (
    tenant_id    TEXT        NOT NULL CHECK (tenant_id <> ''),
    digest       TEXT        NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$'),
    requested_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    not_before   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, digest)
);

ALTER TABLE source_archive_deletions ENABLE ROW LEVEL SECURITY;
ALTER TABLE source_archive_deletions FORCE ROW LEVEL SECURITY;

CREATE POLICY source_archive_deletions_tenant_isolation ON source_archive_deletions
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_worker') THEN
        EXECUTE 'CREATE POLICY source_archive_deletions_worker_cross_tenant ON source_archive_deletions TO loop_runtime_worker USING (true) WITH CHECK (true)';
    END IF;
END
$$;

-- The verbs the engine's source archive queries run, which worker_role_grants_test.go
-- derives from the code.
GRANT SELECT, INSERT, UPDATE, DELETE ON source_archives TO loop_runtime_worker;
GRANT SELECT, INSERT ON source_uploads TO loop_runtime_worker;
GRANT SELECT, INSERT, UPDATE, DELETE ON source_archive_deletions TO loop_runtime_worker;
GRANT USAGE, SELECT ON SEQUENCE source_uploads_id_seq TO loop_runtime_worker;

COMMIT;
