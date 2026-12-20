-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Drops the admitted demands. Deploys and scales admitted after the rollback are no
-- longer measured against the cell; roll the API back with the schema.

BEGIN;

DROP TABLE IF EXISTS environment_demands;

COMMIT;
