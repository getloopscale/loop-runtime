-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Drops the project deletion operations and the registry repository queue. A deletion
-- still running stops where it is; the project can be deleted again.

BEGIN;

DROP TABLE IF EXISTS registry_repository_deletions;
DROP TABLE IF EXISTS project_deletions;

COMMIT;
