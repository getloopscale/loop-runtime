-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Drops the bounds 000095 put on the delivery outbox's resource UIDs.

BEGIN;

ALTER TABLE delivery_retired_uids DROP CONSTRAINT IF EXISTS delivery_retired_uids_resource_uid_length;
ALTER TABLE delivery_cell_states
    DROP CONSTRAINT IF EXISTS delivery_cell_states_status_uid_length,
    DROP CONSTRAINT IF EXISTS delivery_cell_states_bound_uid_length;
ALTER TABLE delivery_commands
    DROP CONSTRAINT IF EXISTS delivery_commands_acked_replaces_uid_length,
    DROP CONSTRAINT IF EXISTS delivery_commands_acked_resource_uid_length;

COMMIT;
