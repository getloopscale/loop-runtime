-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Rolling back loses where each SBOM stands: pending rows keep no SBOM, and the reason of a
-- failed one is gone.

DROP INDEX IF EXISTS idx_release_app_attestations_sbom_pending;

ALTER TABLE release_app_attestations
    DROP CONSTRAINT IF EXISTS release_app_attestations_sbom_attempts_nonneg,
    DROP CONSTRAINT IF EXISTS release_app_attestations_sbom_failed_says_why,
    DROP CONSTRAINT IF EXISTS release_app_attestations_sbom_ready_named,
    DROP CONSTRAINT IF EXISTS release_app_attestations_sbom_status_value,
    DROP COLUMN IF EXISTS sbom_attempts,
    DROP COLUMN IF EXISTS sbom_failure,
    DROP COLUMN IF EXISTS sbom_status;
