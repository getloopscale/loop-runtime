-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Drops the deploy_events view of 000083, the contract half of the move to platform_events.
--
-- 000083 kept the view so the pods of the release before could still read and append deploy
-- events during a rollout. Every API and console now reads platform_events: no engine query
-- names deploy_events, and the console drains platform_events since loop-console#865.

BEGIN;

DROP VIEW IF EXISTS deploy_events;
DROP FUNCTION IF EXISTS deploy_events_append();

COMMIT;
