-- queries/app_attestations.sql — sqlc query definitions for the
-- release_app_attestations table.
--
-- T1.3 of plan 2026-05-29-sqlc-migration-plan v1.3 (Phase
-- 1 pilot — M07 SLSA L3 attestation flow + F-S2-01 FK violation race
-- closure). This store is the canonical per-app sidecar of
-- ADR-0014 (multi-app attestation fix) and ships the tx-batched
-- persistence path that closes the legacy FK race where an attestation
-- INSERT could land before the release row commit.
--
-- Per ADR-1 D2 (pgx/v5) + D3 (emit_methods_with_db_argument) + D6
-- (schema=schema.gen.sql) + EC-3 (snake_case JSON tags via sqlc.yaml).
--
-- Multi-tenant SELECT / UPDATE / DELETE carries `tenant_id` predicate
-- per platform-security-engineer condition 1 + M-1 + M-2 (enforced by
-- cmd/loop-runtime-ops/internal/quality/tenantpredicate gate). Cross-tenant queries marked
-- `-- tenantpredicate:exempt` IMMEDIATELY ABOVE `-- name:`.
--
-- The UPSERT shape preserves the "ALL-signed contract" — every app row
-- is validated by the wrapper BEFORE any INSERT (partial writes would
-- leak signatures for some apps but not others, violating the SLSA L3
-- guarantee that an attestation set is complete-or-absent).

-- name: UpsertAppAttestation :one
-- Idempotent on (release_id, app_name) UNIQUE constraint. The
-- ON CONFLICT clause uses COALESCE(EXCLUDED, current) so a partial
-- update (signature-only, sbom-only) preserves whichever columns the
-- caller did not supply. The wrapper invokes this once per
-- AppAttestation row, after pre-validating digest format + non-empty
-- app_name across the whole slice.
INSERT INTO release_app_attestations (
  id,
  release_id,
  tenant_id,
  app_name,
  image_digest,
  image_signature,
  signed_at,
  sbom_s3_key,
  sbom_format,
  sbom_component_count,
  sbom_status
) VALUES (
  $1, $2, $3, $4, $5, $6, $7, $8, $9, $10,
  -- A row that arrives with its SBOM is ready; one without waits for the SBOM reconciler.
  CASE WHEN $8::text IS NULL THEN 'pending' ELSE 'ready' END
)
ON CONFLICT (release_id, app_name) DO UPDATE SET
  image_digest = EXCLUDED.image_digest,
  image_signature = COALESCE(EXCLUDED.image_signature, release_app_attestations.image_signature),
  signed_at = COALESCE(EXCLUDED.signed_at, release_app_attestations.signed_at),
  sbom_s3_key = COALESCE(EXCLUDED.sbom_s3_key, release_app_attestations.sbom_s3_key),
  sbom_format = COALESCE(EXCLUDED.sbom_format, release_app_attestations.sbom_format),
  sbom_component_count = COALESCE(EXCLUDED.sbom_component_count, release_app_attestations.sbom_component_count),
  sbom_status = CASE WHEN EXCLUDED.sbom_s3_key IS NOT NULL THEN 'ready' ELSE release_app_attestations.sbom_status END,
  sbom_failure = CASE WHEN EXCLUDED.sbom_s3_key IS NOT NULL THEN NULL ELSE release_app_attestations.sbom_failure END
RETURNING *;

-- name: GetBuildAppAttestationsForTenant :many
-- Returns all per-app attestations for the MOST RECENT release of the
-- given build, scoped to the tenant. Cross-tenant queries return empty
-- (no existence leak per ADR-0014). The correlated subquery picks the
-- MAX(created_at) release row for the build+tenant tuple — there can
-- be multiple PROGRESSING/FAILED releases historically; we only surface
-- the latest.
SELECT raa.app_name,
       raa.image_digest,
       raa.image_signature,
       raa.signed_at,
       raa.sbom_s3_key,
       raa.sbom_format,
       raa.sbom_component_count,
       raa.sbom_status,
       raa.sbom_failure,
       raa.created_at,
       raa.updated_at
FROM release_app_attestations raa
INNER JOIN releases r ON r.id = raa.release_id
WHERE r.build_id = $1
  AND r.tenant_id = $2
  AND r.created_at = (
    SELECT MAX(created_at) FROM releases
    WHERE build_id = $1 AND tenant_id = $2
  )
ORDER BY raa.app_name ASC;

-- tenantpredicate:exempt
-- name: UpdateAppSBOM :execrows
-- Updates SBOM metadata for one (release, app) row. Called by
-- build_reconcile_complete after the syft workflow step extracts SBOM
-- output; caller has authenticated the release ownership upstream via
-- the build reconcile loop's release fetch. Returns rows-affected so
-- the wrapper can surface "no matching row" as a typed error (legacy
-- contract: fmt.Errorf "no row matched").
UPDATE release_app_attestations
SET sbom_s3_key = $1,
    sbom_format = $2,
    sbom_component_count = $3,
    sbom_status = 'ready',
    sbom_failure = NULL
WHERE release_id = $4 AND app_name = $5;

-- name: ListSignedAppImagesForCommit :many
-- Returns, per app, the newest signed image any earlier build of the given
-- tenant, project and commit pushed. A new build of that commit reuses these
-- images by digest instead of building them again.
-- Only rows with a signature and a signing time qualify: an unsigned image is
-- never reused.
-- Only builds recorded with the same source archive qualify: an image built from
-- other bytes under the same reference is never reused. An app with no image
-- here is built again under a tag of its own build (naming.BuildImageTag), so
-- the rebuild never meets the immutable tag of the image refused here.
SELECT DISTINCT ON (raa.app_name)
       raa.app_name,
       raa.image_digest,
       b.project_ref,
       raa.image_signature,
       raa.signed_at,
       raa.sbom_s3_key,
       raa.sbom_format,
       raa.sbom_component_count
FROM release_app_attestations raa
INNER JOIN releases r ON r.id = raa.release_id AND r.tenant_id = raa.tenant_id
INNER JOIN builds b ON b.id = r.build_id AND b.tenant_id = r.tenant_id
WHERE raa.tenant_id = $1
  AND b.project_id = $2
  AND b.commit_sha = $3
  AND b.source_digest = sqlc.arg(source_digest)::text
  -- Only builds of the project row of that name now: their images are in that project
  -- id's repositories. A project deleted and made again under the same name has another
  -- id, and the deletion emptied the old one's repositories (#1251).
  AND b.project_ref = (SELECT p.id FROM projects p WHERE p.tenant_id = $1 AND p.name = $2)
  AND raa.image_signature IS NOT NULL
  AND raa.signed_at IS NOT NULL
ORDER BY raa.app_name, raa.created_at DESC;

-- The SBOM reconciler (internal/builds/sbom) works per image: the tenant, the project row
-- whose repositories hold it, the app (the repository) and the digest. Every row of that
-- image moves together, so a release that reused the image gets the same SBOM. These
-- queries run on the worker pool and span tenants.

-- tenantpredicate:exempt
-- name: ListPendingSBOMImages :many
-- The images with a pending row, with the most attempts any of their pending rows counts.
-- A row whose build names no project row has no repository to scan: it is listed with an
-- empty project_ref and the reconciler fails it. project_deleting says a deletion of the
-- whole project row is under way: it removes the image's repository before the project row
-- (#1966), so a scan of it in that window is refused, and the reconciler fails it instead.
SELECT raa.tenant_id,
       COALESCE(b.project_ref, '')::text AS project_ref,
       raa.app_name,
       raa.image_digest,
       MAX(raa.sbom_attempts)::integer AS attempts,
       MIN(raa.created_at)::timestamptz AS pending_since,
       EXISTS (
         SELECT 1 FROM project_deletions pd
         WHERE pd.tenant_id = raa.tenant_id
           AND pd.project_id = b.project_ref
           AND pd.environment = ''
           AND pd.state = 'deleting'
       )::boolean AS project_deleting
FROM release_app_attestations raa
INNER JOIN releases r ON r.id = raa.release_id AND r.tenant_id = raa.tenant_id
INNER JOIN builds b ON b.id = r.build_id AND b.tenant_id = r.tenant_id
WHERE raa.sbom_status = 'pending'
GROUP BY raa.tenant_id, b.project_ref, raa.app_name, raa.image_digest
ORDER BY MIN(raa.created_at)
LIMIT sqlc.arg(max_images)::integer;

-- tenantpredicate:exempt
-- name: ReadySBOMOfImage :one
-- An SBOM some row of the image already has: a pending row with its SBOM (written by an API
-- before this reconciler), or a ready row of an earlier release of the same image.
SELECT raa.sbom_s3_key::text AS sbom_s3_key,
       raa.sbom_format::text AS sbom_format,
       raa.sbom_component_count::integer AS sbom_component_count
FROM release_app_attestations raa
INNER JOIN releases r ON r.id = raa.release_id AND r.tenant_id = raa.tenant_id
INNER JOIN builds b ON b.id = r.build_id AND b.tenant_id = r.tenant_id
WHERE raa.tenant_id = sqlc.arg(tenant_id)
  AND b.project_ref = sqlc.arg(project_ref)::text
  AND raa.app_name = sqlc.arg(app_name)
  AND raa.image_digest = sqlc.arg(image_digest)
  AND raa.sbom_s3_key IS NOT NULL
  AND raa.sbom_format IS NOT NULL
  AND raa.sbom_component_count IS NOT NULL
  AND raa.sbom_status <> 'failed'
ORDER BY raa.created_at
LIMIT 1;

-- tenantpredicate:exempt
-- name: MarkImageSBOMReady :execrows
-- Every pending row of the image gets its SBOM. Rows already ready or failed are left as
-- they are, so a second writer of the same answer changes nothing.
UPDATE release_app_attestations raa
SET sbom_status = 'ready',
    sbom_s3_key = sqlc.arg(sbom_s3_key)::text,
    sbom_format = sqlc.arg(sbom_format)::text,
    sbom_component_count = sqlc.arg(sbom_component_count)::integer,
    sbom_failure = NULL,
    updated_at = now()
FROM releases r, builds b
WHERE r.id = raa.release_id AND r.tenant_id = raa.tenant_id
  AND b.id = r.build_id AND b.tenant_id = r.tenant_id
  AND raa.sbom_status = 'pending'
  AND raa.tenant_id = sqlc.arg(tenant_id)
  AND COALESCE(b.project_ref, '') = sqlc.arg(project_ref)::text
  AND raa.app_name = sqlc.arg(app_name)
  AND raa.image_digest = sqlc.arg(image_digest);

-- tenantpredicate:exempt
-- name: MarkImageSBOMFailed :execrows
-- Every pending row of the image fails with the reason.
UPDATE release_app_attestations raa
SET sbom_status = 'failed',
    sbom_failure = sqlc.arg(sbom_failure)::text,
    updated_at = now()
FROM releases r, builds b
WHERE r.id = raa.release_id AND r.tenant_id = raa.tenant_id
  AND b.id = r.build_id AND b.tenant_id = r.tenant_id
  AND raa.sbom_status = 'pending'
  AND raa.tenant_id = sqlc.arg(tenant_id)
  AND COALESCE(b.project_ref, '') = sqlc.arg(project_ref)::text
  AND raa.app_name = sqlc.arg(app_name)
  AND raa.image_digest = sqlc.arg(image_digest);

-- tenantpredicate:exempt
-- name: CountImageSBOMAttempt :execrows
-- Moves the image's pending rows from attempt seen to seen+1, only while none of them
-- counts more: a second reconciler that saw the same attempt end updates no row, so one
-- ending is counted once. Each attempt has a scan of its own name, never reused.
UPDATE release_app_attestations raa
SET sbom_attempts = sqlc.arg(seen)::integer + 1,
    updated_at = now()
FROM releases r, builds b
WHERE r.id = raa.release_id AND r.tenant_id = raa.tenant_id
  AND b.id = r.build_id AND b.tenant_id = r.tenant_id
  AND raa.sbom_status = 'pending'
  AND raa.sbom_attempts <= sqlc.arg(seen)::integer
  AND raa.tenant_id = sqlc.arg(tenant_id)
  AND COALESCE(b.project_ref, '') = sqlc.arg(project_ref)::text
  AND raa.app_name = sqlc.arg(app_name)
  AND raa.image_digest = sqlc.arg(image_digest)
  AND NOT EXISTS (
    SELECT 1
    FROM release_app_attestations o
    INNER JOIN releases ro ON ro.id = o.release_id AND ro.tenant_id = o.tenant_id
    INNER JOIN builds bo ON bo.id = ro.build_id AND bo.tenant_id = ro.tenant_id
    WHERE o.sbom_status = 'pending'
      AND o.sbom_attempts > sqlc.arg(seen)::integer
      AND o.tenant_id = raa.tenant_id
      AND COALESCE(bo.project_ref, '') = COALESCE(b.project_ref, '')
      AND o.app_name = raa.app_name
      AND o.image_digest = raa.image_digest
  );
