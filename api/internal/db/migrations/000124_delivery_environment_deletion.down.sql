-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Takes this migration back. It refuses to run while any deletion is recorded: the outbox before
-- this migration has no way to carry it, and dropping it would let the environment take revisions
-- again after its deletion.
BEGIN;

-- All the tables the deletion writes or reads, at once and without waiting while holding
-- any (000107): taking them one by one could close a cycle with an outbox call in flight.
DO $$
DECLARE
    deadline TIMESTAMPTZ := clock_timestamp() + interval '5 minutes';
BEGIN
    LOOP
        BEGIN
            LOCK TABLE delivery_environments, delivery_revisions, delivery_commands, delivery_cell_states,
                delivery_operations, workflow_runs, cells, delivery_deletions, delivery_deletion_cells IN ACCESS EXCLUSIVE MODE NOWAIT;
            EXIT;
        EXCEPTION WHEN lock_not_available THEN
            IF clock_timestamp() > deadline THEN
                RAISE EXCEPTION 'the rollback of the environment deletion could not take the delivery tables alone in 5 minutes'
                    USING ERRCODE = 'lock_not_available';
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
END
$$;

-- The forced row security is set aside for the check, as only the owner can: without a
-- tenant scope the owner would see no deletion and drop them all (000106's rollback).
ALTER TABLE delivery_deletions NO FORCE ROW LEVEL SECURITY;
DO $$
BEGIN
    -- Under READ COMMITTED only: a snapshot taken before the locks would miss a deletion
    -- committed while they were awaited.
    IF current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION 'the rollback of the environment deletion runs under READ COMMITTED, not %', current_setting('transaction_isolation')
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (SELECT 1 FROM delivery_deletions) THEN
        RAISE EXCEPTION 'a deletion is recorded: the rollback of the environment deletion would let the environment take revisions again'
            USING ERRCODE = '55000';
    END IF;
END
$$;

DROP FUNCTION delivery_confirm_retirement(TEXT, UUID, UUID);
DROP FUNCTION delivery_record_deletion(TEXT, UUID, UUID, TEXT);
DROP TRIGGER delivery_deletion_blocks_workflow_runs ON workflow_runs;
DROP FUNCTION delivery_deletion_blocks_workflow_runs();
DROP TRIGGER delivery_commands_retirement_not_failed ON delivery_commands;
DROP FUNCTION delivery_commands_retirement_not_failed();
DROP TRIGGER delivery_revisions_after_deletion ON delivery_revisions;
DROP FUNCTION delivery_revisions_after_deletion();
DROP TRIGGER delivery_operations_after_deletion ON delivery_operations;
DROP FUNCTION delivery_operations_after_deletion();
DROP TABLE delivery_deletion_cells;
DROP TABLE delivery_deletions;

DROP TRIGGER delivery_environments_active_guard ON delivery_environments;
CREATE OR REPLACE FUNCTION delivery_environments_active_guard() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF OLD.active_revision IS NOT NULL
       AND (NEW.active_revision IS NULL OR NEW.active_revision < OLD.active_revision) THEN
        RAISE EXCEPTION 'delivery environment % active revision only grows (% to %)',
            OLD.environment_uid, OLD.active_revision, NEW.active_revision USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER delivery_environments_active_guard BEFORE UPDATE OF active_revision ON delivery_environments
    FOR EACH ROW EXECUTE FUNCTION delivery_environments_active_guard();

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

-- No retirement was confirmed without a deletion, so every acknowledged command is an apply.
ALTER TABLE delivery_commands DROP CONSTRAINT delivery_commands_acked;
ALTER TABLE delivery_commands ADD CONSTRAINT delivery_commands_acked CHECK (
    (state = 'acknowledged') = (acked_resource_uid IS NOT NULL AND acked_generation IS NOT NULL
        AND acked_snapshot_digest IS NOT NULL));

COMMIT;
