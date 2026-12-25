-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

BEGIN;

DROP TRIGGER IF EXISTS custom_domains_notify_work ON custom_domains;
DROP FUNCTION IF EXISTS custom_domains_notify_work();

COMMIT;
