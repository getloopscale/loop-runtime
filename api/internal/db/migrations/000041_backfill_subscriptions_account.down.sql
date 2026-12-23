-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

UPDATE subscriptions SET account_id = NULL WHERE account_id IS NOT NULL;
