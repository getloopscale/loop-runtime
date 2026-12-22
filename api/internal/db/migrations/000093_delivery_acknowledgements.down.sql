-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Drops the acknowledgements and the accepted statuses of the delivery outbox.

BEGIN;

DROP TABLE IF EXISTS delivery_retired_uids;
DROP TABLE IF EXISTS delivery_cell_states;
UPDATE delivery_commands SET state = 'failed', last_error = 'blocked before 000093 was rolled back'
    WHERE state = 'blocked';
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_acked_by_claim;
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_acked;
ALTER TABLE delivery_commands DROP COLUMN acked_generation, DROP COLUMN acked_resource_uid;
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_state_check;
ALTER TABLE delivery_commands ADD CONSTRAINT delivery_commands_state_check
    CHECK (state IN ('pending', 'acknowledged', 'superseded', 'failed'));

COMMIT;
