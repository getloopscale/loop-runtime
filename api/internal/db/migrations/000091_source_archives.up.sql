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
-- A reference is written before its object and is not resolvable (object_id is null)
-- until an object is stored: a failed or interrupted upload leaves nothing a build can
-- name. Every publish attempt writes its own object,
-- <tenant>/source/sha256/<digest>/<publication_id>.tar.gz, and a reference resolves to
-- the one its publish confirmed (object_id). A removal names one object id, which no
-- later publish reuses: a DELETE that lands late, after its database connection was
-- lost, can only remove an object nothing names any more, never a later publish of the
-- same bytes.
-- Publishing, resolving and collecting one archive take the same transaction-scoped
-- advisory lock on (tenant, digest); a publish takes a key share lock on its tenant row
-- first, so a team deletion, which locks the rows for update, runs before or after the
-- publish's steps, never between them. source_publications below has the protocol.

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
    object_id   UUID,
    PRIMARY KEY (tenant_id, source_ref)
);

-- The collector looks up, for each archive, whether a build still names it.
CREATE INDEX idx_builds_tenant_commit ON builds (tenant_id, commit_sha);
CREATE INDEX idx_source_archives_digest ON source_archives (tenant_id, digest);
-- A removal and the reconciler look up the reference that resolves to one object.
CREATE INDEX idx_source_archives_object ON source_archives (tenant_id, object_id) WHERE object_id IS NOT NULL;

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

-- source_publications: the publishes in flight, one row per attempt. A publish runs in
-- two transactions, each under the tenant's key share lock and then the archive's lock:
--
--   reserve  records the reference as not resolvable and this row, and commits;
--   write    checks the tenant, the reference and this row again; stores the object
--            under this attempt's id with both locks held and points the reference at
--            it (or, when a reference of the same archive already resolves, points it
--            at that object and stores nothing); deletes this row (only this one); in
--            one transaction.
--
-- A write whose tenant or row is gone stores nothing. A write that fails, or whose
-- connection drops while the store still runs, leaves this row: the reconciler
-- (sourcearchive.Reconciler) drops a row older than its window together with its
-- reservation, and removes, under the archive's lock, any object of the bucket that no
-- reference and no publish accounts for, the objects of deleted tenants included. The
-- window only schedules that recovery: a write that resumes after it finds its row gone.
CREATE TABLE source_publications (
    publication_id UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id      TEXT        NOT NULL,
    source_ref     TEXT        NOT NULL,
    digest         TEXT        NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$'),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    FOREIGN KEY (tenant_id, source_ref) REFERENCES source_archives (tenant_id, source_ref) ON DELETE CASCADE
);

CREATE INDEX idx_source_publications_digest ON source_publications (tenant_id, digest);
CREATE INDEX idx_source_publications_created ON source_publications (created_at);

ALTER TABLE source_publications ENABLE ROW LEVEL SECURITY;
ALTER TABLE source_publications FORCE ROW LEVEL SECURITY;

CREATE POLICY source_publications_tenant_isolation ON source_publications
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_worker') THEN
        EXECUTE 'CREATE POLICY source_publications_worker_cross_tenant ON source_publications TO loop_runtime_worker USING (true) WITH CHECK (true)';
    END IF;
END
$$;

-- source_archive_deletions: the objects to be removed, each by its id, and nothing else.
-- The collector deletes an archive's references and their attempts, and queues their
-- objects, in one transaction; then removes each object and its queue row in another,
-- both under the archive's lock: a crash or a failed removal leaves the row, and the next
-- run removes the object again (removing a missing object succeeds). Deleting a tenant
-- queues the objects of all its references and attempts in the eviction transaction. A
-- queued object is one nothing will name again: no attempt reuses an id, and a write
-- reuses only the object of a resolvable reference. No foreign key to tenants: the queue
-- outlives the tenant it empties.
CREATE TABLE source_archive_deletions (
    tenant_id    TEXT        NOT NULL CHECK (tenant_id <> ''),
    digest       TEXT        NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$'),
    object_id    UUID        NOT NULL,
    requested_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- A removal that failed is retried from next_attempt_at, later after each
    -- failure, so one that keeps failing neither blocks the others nor runs in a
    -- loop; attempts and last_error say why it stays.
    attempts        INT         NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT '-infinity',
    last_error      TEXT,
    PRIMARY KEY (tenant_id, object_id)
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

-- The archive a build was recorded with. A build made before sources were stored has
-- neither, and nothing can be redeployed from it, even if its commit is recorded again
-- later. A build's source is the commit's reference only while it still names these
-- bytes: the second resolution of a submit, the reuse of signed images and the
-- collector's retention all compare the digest and the size.
ALTER TABLE builds
    ADD COLUMN source_digest TEXT CHECK (source_digest ~ '^[0-9a-f]{64}$'),
    ADD COLUMN source_size BIGINT CHECK (source_size > 0),
    ADD CONSTRAINT builds_source_identity_whole CHECK ((source_digest IS NULL) = (source_size IS NULL));

-- The verbs the engine's source archive queries run, which worker_role_grants_test.go
-- derives from the code.
GRANT SELECT, INSERT, UPDATE, DELETE ON source_archives TO loop_runtime_worker;
GRANT SELECT, INSERT ON source_uploads TO loop_runtime_worker;
GRANT SELECT, INSERT, UPDATE, DELETE ON source_archive_deletions TO loop_runtime_worker;
GRANT SELECT, INSERT, DELETE ON source_publications TO loop_runtime_worker;
GRANT USAGE, SELECT ON SEQUENCE source_uploads_id_seq TO loop_runtime_worker;

COMMIT;
