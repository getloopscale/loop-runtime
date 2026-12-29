-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The SBOM of a release's app leaves the build's critical path: a build completes once its
-- images are signed, and the SBOM of each image is made afterwards by the SBOM reconciler
-- (internal/builds/sbom), which is the only one that starts that work. Each row says where
-- its SBOM stands:
--
--   pending  no SBOM yet. The reconciler makes one for the row's image, or copies it from
--            another row of the same image, and moves the row on.
--   ready    sbom_s3_key, sbom_format and sbom_component_count name it.
--   failed   sbom_failure says why, and nothing tries again.
--
-- sbom_attempts counts the scans the reconciler started for the row's image that ended
-- with no answer about the image (a registry credential that expired before the scan ran,
-- a scan that vanished). It is persisted so a restart does not reset it.
--
-- New rows default to pending, so a row an older API writes during a rolling update is
-- picked up too; rows already here are not, since their images may be gone: a row with an
-- SBOM is ready and a row without one failed.

ALTER TABLE release_app_attestations
    ADD COLUMN sbom_status   TEXT    NOT NULL DEFAULT 'pending',
    ADD COLUMN sbom_failure  TEXT,
    ADD COLUMN sbom_attempts INTEGER NOT NULL DEFAULT 0;

-- The owner sees no row under FORCE: lifted for the backfill only, in this migration's
-- transaction, as 000114 does.
ALTER TABLE release_app_attestations NO FORCE ROW LEVEL SECURITY;
UPDATE release_app_attestations
SET sbom_status  = CASE WHEN sbom_s3_key IS NOT NULL THEN 'ready' ELSE 'failed' END,
    sbom_failure = CASE WHEN sbom_s3_key IS NOT NULL THEN NULL ELSE 'no SBOM was recorded for this image' END;
ALTER TABLE release_app_attestations FORCE ROW LEVEL SECURITY;

ALTER TABLE release_app_attestations
    ADD CONSTRAINT release_app_attestations_sbom_status_value
        CHECK (sbom_status IN ('pending', 'ready', 'failed')),
    ADD CONSTRAINT release_app_attestations_sbom_ready_named
        CHECK (sbom_status <> 'ready' OR sbom_s3_key IS NOT NULL),
    ADD CONSTRAINT release_app_attestations_sbom_failed_says_why
        CHECK (sbom_status <> 'failed' OR sbom_failure IS NOT NULL),
    ADD CONSTRAINT release_app_attestations_sbom_attempts_nonneg
        CHECK (sbom_attempts >= 0);

-- The reconciler's work list: the images whose SBOM is still pending.
CREATE INDEX IF NOT EXISTS idx_release_app_attestations_sbom_pending
    ON release_app_attestations (tenant_id, image_digest)
    WHERE sbom_status = 'pending';
