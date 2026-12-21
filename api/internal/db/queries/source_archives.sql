-- source_archives: the canonical archive each source reference of a tenant resolves to.
-- Written when an upload, a push or a preview stages its archive; read when a build is
-- submitted; deleted by the collector once no build and no recent use needs it.

-- name: LockSourceDigest :exec
-- Serializes the writers of one archive object: a stage that records a reference before
-- it uploads, and the collector that deletes the rows and then the object. Held until
-- the end of the transaction.
SELECT pg_advisory_xact_lock(hashtextextended(@tenant_id::text || '/' || @digest::text, 0));

-- name: RecordSourceArchive :one
-- Records the archive of a reference, or keeps the row already there and marks it used.
-- Returns the recorded digest and size, so the caller can refuse a reference that would
-- now name different bytes.
INSERT INTO source_archives (tenant_id, source_ref, digest, size_bytes, origin, commit_sha)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (tenant_id, source_ref) DO UPDATE SET last_used_at = CASE
    WHEN source_archives.digest = EXCLUDED.digest AND source_archives.size_bytes = EXCLUDED.size_bytes
    THEN now() ELSE source_archives.last_used_at END
RETURNING digest, size_bytes;

-- name: ResolveSourceArchive :one
-- Returns the archive of a reference and marks it used, so the collector keeps it while
-- the build it is resolved for is being created. The row lock also waits for a collector
-- that is deleting it: the reference then resolves to nothing, never to a deleted object.
UPDATE source_archives SET last_used_at = now()
WHERE tenant_id = $1 AND source_ref = $2
RETURNING digest, size_bytes, origin, commit_sha;

-- name: ListCollectableSourceDigests :many
-- The archives no build references and no stage or build used since @unused_since.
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

-- name: RecordSourceUpload :exec
-- Keeps where one upload came from, beside the archive its reference resolves to.
INSERT INTO source_uploads (tenant_id, source_ref, commit_sha, tree_modified)
VALUES ($1, $2, $3, $4);

-- name: ListSourceUploads :many
SELECT commit_sha, tree_modified, uploaded_at
FROM source_uploads
WHERE tenant_id = $1 AND source_ref = $2
ORDER BY uploaded_at DESC, id DESC;
