-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Drops the delivery outbox. Commands still pending are lost; nothing delivers them yet.

BEGIN;

DROP TABLE IF EXISTS delivery_commands;
DROP TABLE IF EXISTS delivery_revisions;
DROP TABLE IF EXISTS delivery_environments;
DROP FUNCTION IF EXISTS delivery_commands_guard();
DROP FUNCTION IF EXISTS delivery_environments_guard();

COMMIT;
