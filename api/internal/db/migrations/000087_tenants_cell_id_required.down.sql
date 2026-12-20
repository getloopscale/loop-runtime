-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Rollback of 000087: a tenant written without a cell lands on cell-0 again (#980).

ALTER TABLE tenants ALTER COLUMN cell_id SET DEFAULT 'cell-0';
