-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The payloads written meanwhile keep their event_id: the console delivers them as they are.

BEGIN;

DROP TRIGGER platform_events_event_id ON platform_events;
DROP FUNCTION platform_events_stamp_event_id();

COMMIT;
