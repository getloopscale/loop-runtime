-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- A cell in maintenance takes no new placement, but its delivery agent is still served:
-- the environments already in the cell need rollbacks and deletions. The cell gateway
-- serves active, draining and maintenance, and refuses any other status, including one
-- added later. 000006 described maintenance as rejecting all routing decisions.

COMMENT ON COLUMN cells.status IS
    'active=accept new pinning; draining=existing only; maintenance=no new pinning, existing environments still delivered (rollback, deletion); retired=terminal. The cell gateway serves active, draining and maintenance only.';
