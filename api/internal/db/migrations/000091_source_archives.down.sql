-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Drops the source references. Builds submitted after the rollback cannot resolve their
-- archive; roll the API and the build templates back with the schema.

BEGIN;

DROP TABLE IF EXISTS source_archive_deletions;
DROP TABLE IF EXISTS source_publications;
DROP TABLE IF EXISTS source_uploads;
DROP TABLE IF EXISTS source_archives;
DROP INDEX IF EXISTS idx_builds_tenant_commit;
ALTER TABLE builds DROP CONSTRAINT IF EXISTS builds_source_identity_whole,
    DROP COLUMN IF EXISTS source_size,
    DROP COLUMN IF EXISTS source_digest;

COMMIT;
