-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Reverse M3 Phase-2 enforce: restore the nullable column (M0/M1/M2 window).
ALTER TABLE loop_runtime_api_keys ALTER COLUMN account_id DROP NOT NULL;
ALTER TABLE tenants ALTER COLUMN account_id DROP NOT NULL;
