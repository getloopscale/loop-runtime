-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Unlink tenants from accounts (re-NULL). Pairs with 000038 up.
UPDATE tenants SET account_id = NULL WHERE account_id IS NOT NULL;
