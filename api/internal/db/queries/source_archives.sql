-- source_archives: the canonical archive each source reference of a tenant resolves to.
-- Written when an upload, a push or a preview publishes its archive; read when a build is
-- submitted; deleted by the collector once no build and no recent use needs it.

-- name: LockSourceDigest :exec
-- Serializes everything that touches one archive object: a publish, a resolution, the
-- collector queueing its removal and the collector removing it. Held until the end of
-- the transaction.
SELECT pg_advisory_xact_lock(hashtextextended(@tenant_id::text || '/' || @digest::text, 0));

-- name: ReserveSourceArchive :one
-- First step of a publish, before the object is stored: records the reference as not
-- ready, or keeps the row already there and marks it used. Returns the recorded digest
-- and size, so the caller can refuse a reference that would now name different bytes.
INSERT INTO source_archives (tenant_id, source_ref, digest, size_bytes, origin, commit_sha)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (tenant_id, source_ref) DO UPDATE SET last_used_at = CASE
    WHEN source_archives.digest = EXCLUDED.digest AND source_archives.size_bytes = EXCLUDED.size_bytes
    THEN now() ELSE source_archives.last_used_at END
RETURNING digest, size_bytes;

-- name: LockTenantForSourcePublication :one
-- First statement of both transactions of a publish: a key share lock on the tenant row,
-- which a team deletion's update lock waits for and blocks. No row: the tenant is gone.
SELECT id FROM tenants WHERE id = $1 FOR KEY SHARE;

-- name: InsertSourcePublication :one
-- The attempt a reserve records beside its reference; the write deletes only this row.
INSERT INTO source_publications (tenant_id, source_ref, digest)
VALUES ($1, $2, $3)
RETURNING publication_id::text;

-- name: SourcePublicationLive :one
-- Under both locks, before the write stores anything: whether this attempt's row and the
-- reference it reserved, with the same digest and size, are still there.
SELECT EXISTS (
    SELECT 1 FROM source_publications p
    JOIN source_archives sa ON sa.tenant_id = p.tenant_id AND sa.source_ref = p.source_ref
    WHERE p.publication_id = @publication_id::uuid AND p.tenant_id = @tenant_id
      AND p.source_ref = @source_ref AND p.digest = @digest
      AND sa.digest = @digest AND sa.size_bytes = @size_bytes
) AS live;

-- name: DeleteSourcePublication :exec
DELETE FROM source_publications WHERE publication_id = @publication_id::uuid;

-- name: SourceArchiveObject :one
-- Under the archive's lock, in a write: the object the reference resolves to, or ''
-- while it resolves to none.
SELECT COALESCE(object_id::text, '')::text AS object_id
FROM source_archives WHERE tenant_id = $1 AND source_ref = $2;

-- name: ResolvedObjectOfArchive :one
-- Under the archive's lock, in a write: the object another reference of the same archive
-- resolves to, or ''. All the resolvable references of one archive name one object: each
-- write takes this lock and reuses the object it finds.
SELECT COALESCE((
    SELECT object_id::text FROM source_archives
    WHERE tenant_id = $1 AND digest = $2 AND object_id IS NOT NULL
    LIMIT 1
), '')::text AS object_id;

-- name: ConfirmSourceArchive :execrows
-- Last step of a publish, once its object is stored or found: the reference resolves to it.
UPDATE source_archives SET object_id = @object_id::uuid, last_used_at = now()
WHERE tenant_id = @tenant_id AND source_ref = @source_ref AND digest = @digest AND object_id IS NULL;

-- name: SourceArchiveDigest :one
-- The digest a resolvable reference names, read before the archive's lock is taken.
SELECT digest FROM source_archives WHERE tenant_id = $1 AND source_ref = $2 AND object_id IS NOT NULL;

-- name: ResolveSourceArchive :one
-- Under the archive's lock: returns the archive of a resolvable reference and its object
-- and marks it used, or nothing when the collector removed it while the caller waited.
UPDATE source_archives SET last_used_at = now()
WHERE tenant_id = $1 AND source_ref = $2 AND digest = $3 AND object_id IS NOT NULL
RETURNING digest, size_bytes, origin, commit_sha, COALESCE(object_id::text, '')::text AS object_id;

-- name: ListCollectableSourceDigests :many
-- The archives no build references and no publish or build used since @unused_since. A
-- reference whose publish never finished counts like any other once it is that old.
SELECT DISTINCT sa.tenant_id, sa.digest
FROM source_archives sa
WHERE NOT EXISTS (
    SELECT 1 FROM source_archives keep
    WHERE keep.tenant_id = sa.tenant_id AND keep.digest = sa.digest
      AND (keep.last_used_at >= @unused_since::timestamptz
           OR EXISTS (SELECT 1 FROM builds b WHERE b.tenant_id = keep.tenant_id AND b.commit_sha = keep.source_ref AND b.source_digest = keep.digest))
)
  AND (sa.tenant_id, sa.digest) > (@after_tenant::text, @after_digest::text)
ORDER BY sa.tenant_id, sa.digest
LIMIT @max_digests::int;

-- name: CollectSourceArchive :one
-- Under LockSourceDigest, only if the archive is still collectable (the same rule as
-- ListCollectableSourceDigests, checked again): deletes every reference of one archive,
-- with their attempts by cascade, and queues the removal of the object each reference
-- resolved to and of the object each attempt may have written. Returns how many
-- references went.
WITH gone AS (
    DELETE FROM source_archives sa
    WHERE sa.tenant_id = @tenant_id AND sa.digest = @digest
      AND NOT EXISTS (
        SELECT 1 FROM source_archives keep
        WHERE keep.tenant_id = sa.tenant_id AND keep.digest = sa.digest
          AND (keep.last_used_at >= @unused_since::timestamptz
               OR EXISTS (SELECT 1 FROM builds b WHERE b.tenant_id = keep.tenant_id AND b.commit_sha = keep.source_ref AND b.source_digest = keep.digest))
      )
    RETURNING sa.tenant_id, sa.source_ref, sa.object_id
), queued AS (
    INSERT INTO source_archive_deletions (tenant_id, digest, object_id)
    SELECT @tenant_id::text, @digest::text, object_id FROM gone WHERE object_id IS NOT NULL
    UNION
    SELECT @tenant_id::text, @digest::text, p.publication_id
    FROM source_publications p JOIN gone ON p.tenant_id = gone.tenant_id AND p.source_ref = gone.source_ref
    ON CONFLICT (tenant_id, object_id) DO NOTHING
    RETURNING 1
)
SELECT (SELECT count(*) FROM gone)::int AS references_deleted;

-- tenantpredicate:exempt
-- name: QueueTeamSourceDeletions :execrows
-- Cross-tenant pool, inside a team purge, after the tenants rows are locked and before
-- they go: queues the removal of the object of every reference the teams recorded and of
-- every object a publish of theirs may have written, which the cascade would forget.
INSERT INTO source_archive_deletions (tenant_id, digest, object_id)
SELECT tenant_id, digest, object_id FROM source_archives
WHERE tenant_id = ANY(@tenant_ids::text[]) AND object_id IS NOT NULL
UNION
SELECT tenant_id, digest, publication_id FROM source_publications WHERE tenant_id = ANY(@tenant_ids::text[])
ON CONFLICT (tenant_id, object_id) DO NOTHING;

-- name: ListQueuedSourceDeletions :many
-- Cross-tenant pool, for the collector: one page of the removals due by @due_by, after
-- the cursor (@after_tenant, @after_object) in key order. A run reads every page, so a
-- removal that keeps failing never hides the ones after it.
SELECT tenant_id, digest, object_id::text AS object_id, attempts FROM source_archive_deletions
WHERE next_attempt_at <= @due_by::timestamptz
  AND (tenant_id, object_id) > (@after_tenant::text, @after_object::uuid)
ORDER BY tenant_id, object_id
LIMIT @max_objects::int;

-- name: RecordSourceDeletionFailure :exec
-- A removal that failed stays queued and is retried from @retry_at.
UPDATE source_archive_deletions
SET attempts = attempts + 1, next_attempt_at = @retry_at::timestamptz, last_error = left(@cause::text, 1000)
WHERE tenant_id = @tenant_id AND object_id = @object_id::uuid;

-- name: QueuedSourceDeletionHeld :one
-- Under the archive's lock: whether the removal of one object is still queued, and
-- whether a reference or a publish in flight names that object. The second never holds
-- for a queued object; a removal that finds it refuses to run.
SELECT EXISTS (SELECT 1 FROM source_archive_deletions d WHERE d.tenant_id = @tenant_id AND d.object_id = @object_id::uuid) AS queued,
       (EXISTS (SELECT 1 FROM source_archives sa WHERE sa.tenant_id = @tenant_id AND sa.object_id = @object_id::uuid)
        OR EXISTS (SELECT 1 FROM source_publications p WHERE p.tenant_id = @tenant_id AND p.publication_id = @object_id::uuid)) AS named;

-- tenantpredicate:exempt
-- name: ListStaleSourcePublications :many
-- Cross-tenant pool, for the reconciler: the publishes that started before @started_before
-- and never finished: one page after the cursor @after_id in id order, so one that keeps
-- failing to drop never hides the others.
SELECT publication_id::text AS publication_id, tenant_id, source_ref, digest
FROM source_publications
WHERE created_at < @started_before::timestamptz
  AND publication_id > @after_id::uuid
ORDER BY publication_id
LIMIT @max_rows::int;

-- tenantpredicate:exempt
-- name: AbandonSourcePublication :execrows
-- Under the archive's lock: drops one unfinished publish and, when no other publish of
-- the same reference is in flight, the reference it reserved if it still resolves to
-- no object.
WITH gone AS (
    DELETE FROM source_publications
    WHERE publication_id = @publication_id::uuid
    RETURNING tenant_id, source_ref
)
DELETE FROM source_archives sa
USING gone
WHERE sa.tenant_id = gone.tenant_id AND sa.source_ref = gone.source_ref AND sa.object_id IS NULL
  AND NOT EXISTS (
    SELECT 1 FROM source_publications other
    WHERE other.tenant_id = gone.tenant_id AND other.source_ref = gone.source_ref
      AND other.publication_id <> @publication_id::uuid
  );

-- tenantpredicate:exempt
-- name: SourceObjectAccounted :one
-- Cross-tenant pool, under the archive's lock: whether a reference resolving to it, the
-- publish that writes it or a queued removal accounts for one object. An object nothing
-- accounts for is an orphan.
SELECT EXISTS (SELECT 1 FROM source_archives sa WHERE sa.tenant_id = @tenant_id AND sa.object_id = @object_id::uuid)
    OR EXISTS (SELECT 1 FROM source_publications p WHERE p.tenant_id = @tenant_id AND p.publication_id = @object_id::uuid)
    OR EXISTS (SELECT 1 FROM source_archive_deletions d WHERE d.tenant_id = @tenant_id AND d.object_id = @object_id::uuid) AS accounted;

-- tenantpredicate:exempt
-- name: UnaccountedSourceObjects :many
-- Cross-tenant pool, for the reconciler, without the lock: of one page of objects, the
-- ones nothing accounts for. RemoveOrphan checks each again under the archive's lock.
-- Each entry of @objects is "<tenant_id>/<object_id>"; a tenant id has no slash.
WITH k AS (
    SELECT split_part(e, '/', 1) AS tenant_id, split_part(e, '/', 2)::uuid AS object_id
    FROM unnest(@objects::text[]) AS e
)
SELECT k.tenant_id::text AS tenant_id, k.object_id::text AS object_id
FROM k
WHERE NOT EXISTS (SELECT 1 FROM source_archives sa WHERE sa.tenant_id = k.tenant_id AND sa.object_id = k.object_id)
  AND NOT EXISTS (SELECT 1 FROM source_publications p WHERE p.tenant_id = k.tenant_id AND p.publication_id = k.object_id)
  AND NOT EXISTS (SELECT 1 FROM source_archive_deletions d WHERE d.tenant_id = k.tenant_id AND d.object_id = k.object_id);

-- tenantpredicate:exempt
-- name: SourcePublicationBacklog :one
-- Cross-tenant pool, for the reconciler's metrics: how many publishes are unfinished and
-- when the oldest started.
SELECT count(*)::int AS pending, COALESCE(min(created_at), now())::timestamptz AS oldest
FROM source_publications;

-- name: DeleteQueuedSourceDeletion :exec
DELETE FROM source_archive_deletions WHERE tenant_id = @tenant_id AND object_id = @object_id::uuid;

-- name: RecordSourceUpload :exec
-- Keeps where uploads of a reference came from, beside the archive it resolves to, as
-- a history of distinct consecutive provenances: an upload with the provenance of the
-- latest one adds no row. That covers a request sent again after its answer was lost
-- and a deploy run again from the same commit alike; the history does not tell them
-- apart, and uploads from A, then B, then A again record three rows whether the last
-- is a resend or a new deploy (the CLI never resends an upload by itself). It is not
-- one row per request. The caller holds the archive's lock, so no other upload of the
-- reference runs, and the latest row is the one with the greatest id: uploaded_at is the
-- start of a transaction, and one that began earlier can record later.
INSERT INTO source_uploads (tenant_id, source_ref, commit_sha, tree_modified)
SELECT sqlc.arg(tenant_id)::text, sqlc.arg(source_ref)::text, sqlc.arg(commit_sha)::text, sqlc.arg(tree_modified)::boolean
WHERE NOT EXISTS (
    SELECT 1
    FROM (
        SELECT su.commit_sha, su.tree_modified
        FROM source_uploads su
        WHERE su.tenant_id = sqlc.arg(tenant_id)::text AND su.source_ref = sqlc.arg(source_ref)::text
        ORDER BY su.id DESC
        LIMIT 1
    ) latest
    WHERE latest.commit_sha = sqlc.arg(commit_sha)::text AND latest.tree_modified = sqlc.arg(tree_modified)::boolean
);

-- name: ListSourceUploads :many
-- Newest first in the order the uploads were recorded: id grows with each insert,
-- and the archive's lock orders the inserts. uploaded_at is the start of the
-- recording transaction, which a later record can precede.
SELECT commit_sha, tree_modified, uploaded_at
FROM source_uploads
WHERE tenant_id = $1 AND source_ref = $2
ORDER BY id DESC;
