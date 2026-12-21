-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Drops the source references. Builds submitted after the rollback cannot resolve their
-- archive; roll the API and the build templates back with the schema.

BEGIN;

DROP TABLE IF EXISTS source_archives;

COMMIT;
