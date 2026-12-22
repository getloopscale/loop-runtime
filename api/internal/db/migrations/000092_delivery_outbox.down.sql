-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Drops the delivery outbox. Commands still pending are lost; nothing delivers them yet.

BEGIN;

DROP TABLE IF EXISTS delivery_commands;
DROP TABLE IF EXISTS delivery_revisions;
DROP TABLE IF EXISTS delivery_environments;

COMMIT;
