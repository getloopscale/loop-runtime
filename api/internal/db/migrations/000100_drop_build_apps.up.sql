-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- build_apps goes (#1018). Nothing in the API ever wrote it: a build records its apps in
-- builds.apps_spec at submission. The project deletion listed the image repositories to
-- delete from build_apps, found none, and ended done with every ECR repository left behind.
-- The queries now read apps_spec, and the empty table goes so that no query or test reads it
-- again.

BEGIN;

DROP TABLE build_apps;

COMMIT;
