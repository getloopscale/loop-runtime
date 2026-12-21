-- source_archives: the canonical archive each source reference of a tenant resolves to.
-- Written when an upload, a push or a preview stages its archive; read when a build is
-- submitted.

-- name: RecordSourceArchive :one
-- Records the archive of a reference, or keeps the row already there. Returns the
-- recorded digest and size, so the caller can refuse a reference that would now name
-- different bytes.
INSERT INTO source_archives (tenant_id, source_ref, digest, size_bytes, origin, commit_sha)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (tenant_id, source_ref) DO UPDATE SET source_ref = source_archives.source_ref
RETURNING digest, size_bytes;

-- name: GetSourceArchive :one
SELECT digest, size_bytes, origin, commit_sha
FROM source_archives
WHERE tenant_id = $1 AND source_ref = $2;
