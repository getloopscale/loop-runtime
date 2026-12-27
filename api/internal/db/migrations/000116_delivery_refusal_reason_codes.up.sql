-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Two failure codes of events.FailureReason for a deploy the delivery outbox refused:
-- ENVIRONMENT_RECOVERING (the environment recovers from a database restore) and
-- DELIVERY_OPERATION_CONFLICT (the operation already asked for another release). The build
-- fails with them at the refusal. events.FailureReason is one closed set for every terminal
-- failure event, so the failed transition takes them too
-- (TestDeliveryReasonCodesMatchTheSchema). The set only widens: no recorded row changes, and
-- the starting state of a change of configuration keeps the empty code.

BEGIN;

CREATE OR REPLACE FUNCTION delivery_reason_code_fits(p_transition TEXT, p_reason_code TEXT)
RETURNS BOOLEAN
LANGUAGE sql IMMUTABLE STRICT
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT CASE p_transition
        WHEN 'pending' THEN p_reason_code = ''
        WHEN 'starting' THEN p_reason_code = ''
        WHEN 'in_flight' THEN p_reason_code = ''
        WHEN 'succeeded' THEN p_reason_code = ''
        WHEN 'failed' THEN p_reason_code IN ('SYNC_TIMEOUT',
            'HEALTH_PROBE_FAILED',
            'IMAGE_PULL_FAILED',
            'ACTIVATION_FAILED',
            'SECRET_SYNC_FAILED',
            'DELIVERY_FAILED',
            'DELIVERY_TIMEOUT',
            'RELEASE_TIMEOUT',
            'ANALYSIS_FAILED',
            'POD_UNHEALTHY',
            'USER_ABORTED',
            'PROGRESS_DEADLINE_EXCEEDED',
            'BUILD_FAILED',
            'BUILD_TIMEOUT',
            'SOURCE_UNAVAILABLE',
            'APP_SPEC_INVALID',
            'BUILD_SUBMIT_FAILED',
            'BUILD_LOST',
            'IMAGE_SIZE_EXCEEDED',
            'CELL_CAPACITY_EXCEEDED',
            'MANIFEST_RENDER_FAILED',
            'PLATFORM_ERROR',
            'ENVIRONMENT_RECOVERING',
            'DELIVERY_OPERATION_CONFLICT')
        WHEN 'cancelled' THEN p_reason_code = 'CANCELLED_BY_USER'
        WHEN 'superseded' THEN p_reason_code = 'SUPERSEDED'
        ELSE false
    END
$$;

COMMIT;
