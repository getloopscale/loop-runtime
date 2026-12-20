-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Rollback of 000086: releases and rollbacks are read by project name again, so a project
-- recreated under a deleted project's name lists the deleted project's rollbacks and its
-- release lookups see the deleted project's releases (#909).

BEGIN;

DROP INDEX IF EXISTS idx_rollbacks_project_ref;
DROP INDEX IF EXISTS idx_releases_project_ref;
ALTER TABLE rollbacks DROP COLUMN IF EXISTS project_ref;
ALTER TABLE releases DROP COLUMN IF EXISTS project_ref;

COMMIT;
