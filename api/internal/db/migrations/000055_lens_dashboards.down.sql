-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Reverse 000055: drop the lens dashboards table (drops its index with it).
DROP TABLE IF EXISTS lens_dashboards;
