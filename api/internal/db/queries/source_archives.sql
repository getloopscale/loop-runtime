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

-- name: CancelSourceDeletion :exec
-- A publish that confirmed its reference, under its tenant's key share lock, drops a
-- removal the collector had queued for the same archive: the object is named again. A
-- deletion of the tenant cannot have queued it, since that runs under the update lock.
DELETE FROM source_archive_deletions WHERE tenant_id = $1 AND digest = $2;

-- name: ConfirmSourceArchive :execrows
-- Last step of a publish, once the object is stored: the reference becomes resolvable.
UPDATE source_archives SET ready = true, last_used_at = now()
WHERE tenant_id = $1 AND source_ref = $2 AND digest = $3;

-- name: SourceArchiveDigest :one
-- The digest a resolvable reference names, read before the archive's lock is taken.
SELECT digest FROM source_archives WHERE tenant_id = $1 AND source_ref = $2 AND ready;

-- name: ResolveSourceArchive :one
-- Under the archive's lock: returns the archive of a resolvable reference and marks it
-- used, or nothing when the collector removed it while the caller waited for the lock.
UPDATE source_archives SET last_used_at = now()
WHERE tenant_id = $1 AND source_ref = $2 AND digest = $3 AND ready
RETURNING digest, size_bytes, origin, commit_sha;

-- name: ListCollectableSourceDigests :many
-- The archives no build references and no publish or build used since @unused_since. A
-- reference whose publish never finished counts like any other once it is that old.
SELECT DISTINCT sa.tenant_id, sa.digest
FROM source_archives sa
WHERE NOT EXISTS (
    SELECT 1 FROM source_archives keep
    WHERE keep.tenant_id = sa.tenant_id AND keep.digest = sa.digest
      AND (keep.last_used_at >= @unused_since::timestamptz
           OR EXISTS (SELECT 1 FROM builds b WHERE b.tenant_id = keep.tenant_id AND b.commit_sha = keep.source_ref))
)
ORDER BY sa.tenant_id, sa.digest
LIMIT @max_digests::int;

-- name: DeleteCollectableSourceArchives :execrows
-- Deletes every reference of one archive, only if the archive is still collectable: the
-- same rule as ListCollectableSourceDigests, checked again under LockSourceDigest.
DELETE FROM source_archives sa
WHERE sa.tenant_id = @tenant_id AND sa.digest = @digest
  AND NOT EXISTS (
    SELECT 1 FROM source_archives keep
    WHERE keep.tenant_id = sa.tenant_id AND keep.digest = sa.digest
      AND (keep.last_used_at >= @unused_since::timestamptz
           OR EXISTS (SELECT 1 FROM builds b WHERE b.tenant_id = keep.tenant_id AND b.commit_sha = keep.source_ref))
  );

-- name: QueueSourceDeletion :exec
-- Records that the object of an archive is to be removed, before it is.
INSERT INTO source_archive_deletions (tenant_id, digest) VALUES ($1, $2)
ON CONFLICT (tenant_id, digest) DO NOTHING;

-- tenantpredicate:exempt
-- name: QueueTeamSourceDeletions :execrows
-- Cross-tenant pool, inside a team purge, after the tenants rows are locked and before
-- they go: queues the removal of every archive the teams recorded or a publish of theirs
-- reserved, which the cascade of the purge would forget.
INSERT INTO source_archive_deletions (tenant_id, digest)
SELECT tenant_id, digest FROM source_archives WHERE tenant_id = ANY(@tenant_ids::text[])
UNION
SELECT tenant_id, digest FROM source_publications WHERE tenant_id = ANY(@tenant_ids::text[])
ON CONFLICT (tenant_id, digest) DO NOTHING;

-- name: ListQueuedSourceDeletions :many
SELECT tenant_id, digest FROM source_archive_deletions
ORDER BY requested_at, tenant_id, digest
LIMIT @max_digests::int;

-- name: QueuedSourceDeletionHeld :one
-- Under the archive's lock: whether its removal is still queued, and whether a reference
-- or a publish in flight names it.
SELECT EXISTS (SELECT 1 FROM source_archive_deletions d WHERE d.tenant_id = $1 AND d.digest = $2) AS queued,
       (EXISTS (SELECT 1 FROM source_archives sa WHERE sa.tenant_id = $1 AND sa.digest = $2)
        OR EXISTS (SELECT 1 FROM source_publications p WHERE p.tenant_id = $1 AND p.digest = $2)) AS referenced;

-- tenantpredicate:exempt
-- name: ListStaleSourcePublications :many
-- Cross-tenant pool, for the reconciler: the publishes that started before @started_before
-- and never finished.
SELECT publication_id::text AS publication_id, tenant_id, source_ref, digest
FROM source_publications
WHERE created_at < @started_before::timestamptz
ORDER BY created_at
LIMIT @max_rows::int;

-- tenantpredicate:exempt
-- name: AbandonSourcePublication :execrows
-- Under the archive's lock: drops one unfinished publish and, when no other publish of
-- the same reference is in flight, the reference it reserved if it is still not ready.
WITH gone AS (
    DELETE FROM source_publications
    WHERE publication_id = @publication_id::uuid
    RETURNING tenant_id, source_ref
)
DELETE FROM source_archives sa
USING gone
WHERE sa.tenant_id = gone.tenant_id AND sa.source_ref = gone.source_ref AND NOT sa.ready
  AND NOT EXISTS (
    SELECT 1 FROM source_publications other
    WHERE other.tenant_id = gone.tenant_id AND other.source_ref = gone.source_ref
      AND other.publication_id <> @publication_id::uuid
  );

-- tenantpredicate:exempt
-- name: SourceObjectAccounted :one
-- Cross-tenant pool: whether a reference, a publish in flight or a queued removal
-- accounts for the object of an archive. An object nothing accounts for is an orphan.
SELECT EXISTS (SELECT 1 FROM source_archives sa WHERE sa.tenant_id = @tenant_id AND sa.digest = @digest)
    OR EXISTS (SELECT 1 FROM source_publications p WHERE p.tenant_id = @tenant_id AND p.digest = @digest)
    OR EXISTS (SELECT 1 FROM source_archive_deletions d WHERE d.tenant_id = @tenant_id AND d.digest = @digest) AS accounted;

-- name: DeleteQueuedSourceDeletion :exec
DELETE FROM source_archive_deletions WHERE tenant_id = $1 AND digest = $2;

-- name: RecordSourceUpload :exec
-- Keeps where one upload came from, beside the archive its reference resolves to.
INSERT INTO source_uploads (tenant_id, source_ref, commit_sha, tree_modified)
VALUES ($1, $2, $3, $4);

-- name: ListSourceUploads :many
SELECT commit_sha, tree_modified, uploaded_at
FROM source_uploads
WHERE tenant_id = $1 AND source_ref = $2
ORDER BY uploaded_at DESC, id DESC;
