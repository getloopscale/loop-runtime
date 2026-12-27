-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

BEGIN;

DROP FUNCTION workflow_run_output_tombstoned(UUID);

CREATE OR REPLACE FUNCTION workflow_immutable_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- Each table's fields are read only under its own name: PL/pgSQL resolves a field of OLD
    -- when it plans the expression, whatever the other operands are.
    IF TG_OP = 'UPDATE' THEN
        IF TG_TABLE_NAME = 'workflow_run_pods' THEN
            IF OLD.state = 'admitted' AND NEW.state <> 'admitted'
               AND (to_jsonb(NEW) - 'state' - 'ended_at') = (to_jsonb(OLD) - 'state' - 'ended_at') THEN
                RETURN NEW;
            END IF;
        ELSIF TG_TABLE_NAME = 'workflow_run_intents' THEN
            IF OLD.state = 'open' AND NEW.state <> 'open'
               AND (to_jsonb(NEW) - 'state' - 'resolved_at') = (to_jsonb(OLD) - 'state' - 'resolved_at') THEN
                RETURN NEW;
            END IF;
        ELSIF TG_TABLE_NAME = 'workflow_run_outputs' THEN
            IF OLD.collected_at IS NULL AND NEW.collected_at IS NOT NULL
               -- intact is generated, and NEW holds no generated value before the row is written.
               AND (to_jsonb(NEW) - 'collected_at' - 'intact') = (to_jsonb(OLD) - 'collected_at' - 'intact') THEN
                RETURN NEW;
            END IF;
        END IF;
    END IF;
    RAISE EXCEPTION '% rows never change but along their protocol', TG_TABLE_NAME USING ERRCODE = 'check_violation';
END
$$;

DROP INDEX idx_workflow_run_outputs_uncollected;
ALTER TABLE workflow_run_outputs
    DROP CONSTRAINT workflow_run_outputs_tombstone_after_collection,
    DROP COLUMN tombstoned_at;

COMMIT;
