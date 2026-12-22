-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Bounds the resource UIDs the delivery outbox keeps to 128 bytes. A Kubernetes UID is a
-- 36-byte UUID. Without a bound, a UID could be bound and then never retired: the key of
-- delivery_retired_uids holds the UID, and a B-tree key is at most 2704 bytes, so the
-- rebinding that retires a long UID failed on every attempt. The store refuses a longer
-- UID before any statement; these constraints refuse it in a direct call too.
-- They are NOT VALID: every new write is checked, and a row written before is left as it
-- is, so a database that holds a longer UID still migrates. Nothing serves the outbox's
-- acknowledgements before the cell gateway's reply routes, which ship with this bound.

BEGIN;

ALTER TABLE delivery_commands
    ADD CONSTRAINT delivery_commands_acked_resource_uid_length CHECK (octet_length(acked_resource_uid) <= 128) NOT VALID,
    ADD CONSTRAINT delivery_commands_acked_replaces_uid_length CHECK (octet_length(acked_replaces_uid) <= 128) NOT VALID;
ALTER TABLE delivery_cell_states
    ADD CONSTRAINT delivery_cell_states_bound_uid_length CHECK (octet_length(bound_uid) <= 128) NOT VALID,
    ADD CONSTRAINT delivery_cell_states_status_uid_length CHECK (octet_length(status_uid) <= 128) NOT VALID;
ALTER TABLE delivery_retired_uids
    ADD CONSTRAINT delivery_retired_uids_resource_uid_length CHECK (octet_length(resource_uid) <= 128) NOT VALID;

COMMIT;
