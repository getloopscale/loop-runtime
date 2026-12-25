-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Rollback of 000084: loop_runtime_worker keeps the INSERT of 000068 and loses the SELECT
-- that InsertPlatformEvent's RETURNING needs, so release activation fails again.

REVOKE SELECT ON platform_events FROM loop_runtime_worker;
