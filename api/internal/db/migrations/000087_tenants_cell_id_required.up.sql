-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- tenants.cell_id has no default (#980). Migration 000061 gave it 'cell-0', and every tenant
-- written without a cell landed on cell-0 whatever placement would have chosen: the console
-- inserted customer teams that way, and a capacity run put every app on one cell while the
-- other stood empty. A tenant is placed by the engine (POST /internal/v1/tenants, or the
-- bootstrap path) or named with its cell by a seed; a writer that skips both now fails at the
-- INSERT with a NOT NULL violation on cell_id instead of landing on cell-0 in silence.
--
-- The column stays NOT NULL. Existing rows keep their cell.

ALTER TABLE tenants ALTER COLUMN cell_id DROP DEFAULT;
