-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Drops the acknowledgements and the accepted statuses of the delivery outbox. A blocked
-- command becomes failed, the end 000092 knows; the guard trigger and the forced row
-- security are set aside for that one statement, as only the owner can.

BEGIN;

DROP FUNCTION IF EXISTS delivery_report_status(TEXT, UUID, TEXT, BIGINT, BIGINT, BIGINT, BIGINT, BIGINT, BOOLEAN, TEXT);
DROP FUNCTION IF EXISTS delivery_acknowledge_command(TEXT, UUID, UUID, TEXT, BIGINT, TEXT, TEXT);
DROP TABLE IF EXISTS delivery_retired_uids;
DROP TABLE IF EXISTS delivery_cell_states;
ALTER TABLE delivery_commands DISABLE TRIGGER delivery_commands_guard;
ALTER TABLE delivery_commands NO FORCE ROW LEVEL SECURITY;
UPDATE delivery_commands SET state = 'failed', last_error = 'blocked before 000093 was rolled back'
    WHERE state = 'blocked';
ALTER TABLE delivery_commands FORCE ROW LEVEL SECURITY;
ALTER TABLE delivery_commands ENABLE TRIGGER delivery_commands_guard;
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_acked_by_claim;
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_acked;
ALTER TABLE delivery_commands DROP COLUMN acked_replaces_uid, DROP COLUMN acked_generation, DROP COLUMN acked_resource_uid;
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_state_check;
ALTER TABLE delivery_commands ADD CONSTRAINT delivery_commands_state_check
    CHECK (state IN ('pending', 'acknowledged', 'superseded', 'failed'));

COMMIT;
