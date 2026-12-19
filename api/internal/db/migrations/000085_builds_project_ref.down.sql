-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Rollback of 000085: builds are listed by project name again, so a project recreated under
-- a deleted project's name lists the deleted project's builds as its own (#908).

BEGIN;

DROP INDEX IF EXISTS idx_builds_project_ref;
ALTER TABLE builds DROP COLUMN IF EXISTS project_ref;

COMMIT;
