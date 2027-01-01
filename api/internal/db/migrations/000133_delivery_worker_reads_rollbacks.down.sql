-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Takes this migration back: the worker role no longer reads rollbacks.
BEGIN;

REVOKE SELECT ON rollbacks FROM loop_runtime_worker;

COMMIT;
