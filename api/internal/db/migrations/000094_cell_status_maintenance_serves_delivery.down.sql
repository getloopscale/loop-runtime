-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Restores the comment 000006 set on cells.status.

COMMENT ON COLUMN cells.status IS
    'active=accept new pinning; draining=existing only; maintenance=reject all; retired=terminal.';
