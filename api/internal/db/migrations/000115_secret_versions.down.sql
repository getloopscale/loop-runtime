-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

BEGIN;

DROP FUNCTION secret_revoke_previous_values(TEXT, TEXT, TEXT, TEXT, TEXT);
DROP FUNCTION secret_write(TEXT, TEXT, TEXT, TEXT, TEXT, TEXT, BYTEA);
DROP TABLE secret_version_entries;
DROP TABLE secret_versions;
DROP TABLE secret_version_heads;
DROP FUNCTION secret_version_immutable_guard();

COMMIT;
