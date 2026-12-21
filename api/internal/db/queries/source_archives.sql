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

-- name: IntendSourcePublication :exec
-- Before a publish stores its object: a removal of the object, due once the publish's
-- window has passed, that the publish deletes when it confirms. It never brings a
-- queued removal forward.
INSERT INTO source_archive_deletions (tenant_id, digest, not_before)
VALUES (@tenant_id, @digest, now() + make_interval(secs => @window_seconds::double precision))
ON CONFLICT (tenant_id, digest) DO UPDATE
SET not_before = GREATEST(source_archive_deletions.not_before, EXCLUDED.not_before);

-- name: CancelSourceDeletion :exec
-- A publish that confirmed its reference deletes the removal it intended, and with it any
-- removal the collector had queued for the same archive.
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
-- Cross-tenant pool, inside a team purge, before the tenants go: queues the removal of
-- every archive the teams recorded, which the cascade of the purge would forget.
INSERT INTO source_archive_deletions (tenant_id, digest)
SELECT DISTINCT tenant_id, digest FROM source_archives WHERE tenant_id = ANY(@tenant_ids::text[])
ON CONFLICT (tenant_id, digest) DO NOTHING;

-- name: ListQueuedSourceDeletions :many
-- The removals that are due: a publish's intent waits for the end of its window.
SELECT tenant_id, digest FROM source_archive_deletions
WHERE not_before <= now()
ORDER BY requested_at, tenant_id, digest
LIMIT @max_digests::int;

-- name: QueuedSourceDeletionHeld :one
-- Under the archive's lock: whether its removal is still queued and due, and whether a
-- reference names it.
SELECT EXISTS (SELECT 1 FROM source_archive_deletions d WHERE d.tenant_id = $1 AND d.digest = $2 AND d.not_before <= now()) AS queued,
       EXISTS (SELECT 1 FROM source_archives sa WHERE sa.tenant_id = $1 AND sa.digest = $2) AS referenced;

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
