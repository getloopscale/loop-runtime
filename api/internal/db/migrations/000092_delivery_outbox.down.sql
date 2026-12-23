-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Drops the delivery outbox. Commands still pending are lost; nothing delivers them yet.

BEGIN;

DROP FUNCTION IF EXISTS delivery_fail_command(TEXT, UUID, UUID, TEXT);
DROP FUNCTION IF EXISTS delivery_defer_command(TEXT, UUID, UUID, FLOAT8, TEXT);
DROP FUNCTION IF EXISTS delivery_current_claim(TEXT, UUID, UUID);
DROP FUNCTION IF EXISTS delivery_claim_commands(TEXT, FLOAT8, INTEGER);
DROP FUNCTION IF EXISTS delivery_settle_operation(TEXT, UUID, UUID);
DROP FUNCTION IF EXISTS delivery_record_revision(TEXT, UUID, UUID, TEXT, TEXT, BYTEA);
DROP FUNCTION IF EXISTS delivery_register_environment(TEXT, TEXT, TEXT, TEXT);
DROP TABLE IF EXISTS delivery_commands;
DROP TABLE IF EXISTS delivery_revisions;
DROP TABLE IF EXISTS delivery_environments;
DROP FUNCTION IF EXISTS delivery_commands_guard();
DROP FUNCTION IF EXISTS delivery_environments_guard();

COMMIT;
