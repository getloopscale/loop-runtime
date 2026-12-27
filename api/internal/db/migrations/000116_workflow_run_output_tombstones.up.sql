-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Single executions of agentic workflows: the tombstone of a losing output (WorkflowRun.tla,
-- KeyStaysOccupied and KeepWinner). The collection marks a losing output collected
-- (workflow_run_collect_output, 000111), then the results service replaces the object at its
-- key with a tombstone of its own, under the precondition of the exact object it replaces,
-- removes the losing version, and records the tombstone here. The key never holds nothing
-- again, so a PUT still in flight with the producer's authorization can never take it.
--
-- The service may stop between any two of those steps. A collected output with no
-- tombstone recorded is collected again by the next pass, which reads the key first.

BEGIN;

ALTER TABLE workflow_run_outputs
    ADD COLUMN tombstoned_at TIMESTAMPTZ,
    ADD CONSTRAINT workflow_run_outputs_tombstone_after_collection
        CHECK (tombstoned_at IS NULL OR collected_at IS NOT NULL);

-- The outputs the collection still has to finish: of an ended run, not its winner, not the
-- input of another run, and not tombstoned yet.
CREATE INDEX idx_workflow_run_outputs_uncollected ON workflow_run_outputs (run_id) WHERE tombstoned_at IS NULL;

-- The rows of workflow_run_outputs change along their protocol only: collected once, then
-- tombstoned once, every other field as it was.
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
            IF OLD.collected_at IS NOT NULL AND OLD.tombstoned_at IS NULL AND NEW.tombstoned_at IS NOT NULL
               AND (to_jsonb(NEW) - 'tombstoned_at' - 'intact') = (to_jsonb(OLD) - 'tombstoned_at' - 'intact') THEN
                RETURN NEW;
            END IF;
        END IF;
    END IF;
    RAISE EXCEPTION '% rows never change but along their protocol', TG_TABLE_NAME USING ERRCODE = 'check_violation';
END
$$;

-- Records that the key of collected output p_output_id holds the results service's
-- tombstone and the losing version is gone. Only for a collected output (LW005); recording it
-- again returns.
CREATE FUNCTION workflow_run_output_tombstoned(p_output_id UUID)
RETURNS VOID
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    o public.workflow_run_outputs;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_output_tombstoned');
    IF p_output_id IS NULL THEN
        RAISE EXCEPTION 'workflow_run_output_tombstoned takes an output' USING ERRCODE = 'LW006';
    END IF;
    SELECT * INTO o FROM public.workflow_run_outputs x WHERE x.output_id = p_output_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'output % is not in scope', p_output_id USING ERRCODE = 'LW003';
    END IF;
    PERFORM public.workflow_run_lock(o.run_id, NULL);
    SELECT * INTO o FROM public.workflow_run_outputs x WHERE x.output_id = p_output_id;
    IF o.tombstoned_at IS NOT NULL THEN
        RETURN;
    END IF;
    IF o.collected_at IS NULL THEN
        RAISE EXCEPTION 'output % was not collected', p_output_id USING ERRCODE = 'LW005';
    END IF;
    UPDATE public.workflow_run_outputs x SET tombstoned_at = clock_timestamp() WHERE x.output_id = p_output_id;
END
$$;

REVOKE ALL ON FUNCTION workflow_run_output_tombstoned(UUID) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION workflow_run_output_tombstoned(UUID) TO loop_runtime_worker;

COMMIT;
