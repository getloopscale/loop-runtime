-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Single executions of agentic workflows: the decisions (WorkflowRun.tla) and the privileges
-- of the whole set (000107 to 000111).
--
-- Every decision is taken from the recorded facts, under the locks of workflow_run_lock, in
-- one transaction with the terminal event it emits. Each step below is conditional on the
-- state it leaves, so one call applies every step the facts allow, in this order:
--   Lost             Running with its Job gone, or Pending or Running with its WorkflowRun
--                    gone, and no terminal condition read            -> Unknown
--   ObserveComplete  Running, or Unknown before the deadline ran out, and the Job Complete
--                                                                    -> AwaitingOutput
--   Succeed          AwaitingOutput or Unknown, the Job Complete, and the first output that
--                    can still win is eligible                       -> Succeeded
--   FailJob          Running or Unknown, and the Job Failed          -> Failed (JobFailed)
--   OutputDeadline   AwaitingOutput, the deadline out, no eligible output, every intent
--                    resolved and the outcome of every producer that held one known
--                                                                    -> Failed (OutputDeadline)
--   EvidenceLost     ... the same, but such a producer was fenced before its outcome
--                                                                    -> Unknown
--   CancelConfirm    Cancelling, the stop acknowledged, no Job at the run's name and the
--                    outcome of every admitted pod                   -> Cancelled
--   ReleaseReservation  a terminal run, under the same conditions as CancelConfirm
--                                                                    -> capacity released
-- Nothing decides a run in Cancelling but its confirmation.
--
-- An output is eligible when its producer was admitted for the bound Job, the cell reported
-- the producer succeeded, and its content matches what the producer declared. The first
-- output recorded that can still win goes first: one whose producer was admitted for the
-- bound Job and has not ended without success (SuccessFirstRecorded).
--
-- The functions raise these errors:
--   LW003 the run is not in the caller's scope
--   LW005 the run's state does not allow the transition
--   LW006 a NULL or invalid argument

BEGIN;

-- The first recorded output of run p_run_id that can still win (EarlierContender), and
-- whether its producer succeeded. The checks of the bound Job (SuccessNeedsBound) are the
-- one place where a pod recorded for another Job, by any path, cannot win.
CREATE FUNCTION workflow_run_first_contender(run public.workflow_runs, OUT output_id UUID, OUT producer_succeeded BOOLEAN)
LANGUAGE sql STABLE
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT o.output_id, p.state = 'succeeded'
    FROM public.workflow_run_outputs o
    JOIN public.workflow_run_pods p ON p.run_id = o.run_id AND p.pod_uid = o.pod_uid
    WHERE o.run_id = run.run_id AND o.intact
      AND o.job_uid = run.job_uid AND p.job_uid = run.job_uid
      AND p.state IN ('admitted', 'succeeded')
    ORDER BY o.record_seq
    LIMIT 1
$$;

-- Whether run p_run_id holds an eligible output, whatever its order.
CREATE FUNCTION workflow_run_has_eligible(run public.workflow_runs)
RETURNS BOOLEAN
LANGUAGE sql STABLE
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT EXISTS (
        SELECT 1 FROM public.workflow_run_outputs o
        JOIN public.workflow_run_pods p ON p.run_id = o.run_id AND p.pod_uid = o.pod_uid
        WHERE o.run_id = run.run_id AND o.intact
          AND o.job_uid = run.job_uid AND p.job_uid = run.job_uid AND p.state = 'succeeded')
$$;

-- Whether the cell reported the run stopped: the stop acknowledged (CancelNeedsStop), no Job
-- at the run's name after it (CancelNeedsNoJob), and the outcome of every pod the gate
-- admitted (CancelNeedsOutcomes).
CREATE FUNCTION workflow_run_stopped(run public.workflow_runs)
RETURNS BOOLEAN
LANGUAGE sql STABLE
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT run.cell_acked_generation = 2 AND run.name_empty
       AND NOT EXISTS (SELECT 1 FROM public.workflow_run_pods p WHERE p.run_id = run.run_id AND p.state = 'admitted')
$$;

-- The terminal of run p_run_id: its state, reason and event. The stop obligation of a
-- terminal run is written with it.
CREATE FUNCTION workflow_run_end(p_run_id UUID, p_state TEXT, p_reason TEXT, p_winner UUID)
RETURNS public.workflow_runs
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    run public.workflow_runs;
    mode TEXT;
BEGIN
    -- No run ends while its environment recovers from a restore (LD020): the facts that
    -- decided it may be replaced. The caller retries, and the run ends once the
    -- environment serves again. workflow_run_lock holds the environment's row.
    SELECT e.recovery_mode INTO mode FROM public.workflow_runs r
    JOIN public.delivery_environments e ON e.environment_uid = r.environment_uid
    WHERE r.run_id = p_run_id;
    IF FOUND AND mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment of run % is in %: no run ends until recovery ends', p_run_id, mode
            USING ERRCODE = 'LD020';
    END IF;
    UPDATE public.workflow_runs r
    SET state = p_state, failure_reason = p_reason, unknown_reason = NULL, winner_output_id = p_winner,
        cell_generation = 2, terminal_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE r.run_id = p_run_id RETURNING * INTO run;
    PERFORM public.workflow_run_event(run, lower(p_state));
    RETURN run;
END
$$;

CREATE FUNCTION workflow_run_decide(p_run_id UUID)
RETURNS public.workflow_runs
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    run public.workflow_runs;
    wf public.workflows;
    stg public.workflow_stages;
    first_output UUID;
    first_succeeded BOOLEAN;
BEGIN
    SELECT * INTO run FROM public.workflow_runs r WHERE r.run_id = p_run_id FOR NO KEY UPDATE;
    SELECT * INTO wf FROM public.workflows w WHERE w.workflow_id = run.workflow_id;

    IF run.job_condition = 'none'
       AND ((run.state = 'Running' AND run.job_gone) OR (run.state IN ('Pending', 'Running') AND run.run_gone)) THEN
        UPDATE public.workflow_runs r
        SET state = 'Unknown', unknown_reason = CASE WHEN r.job_gone THEN 'JobLost' ELSE 'RunLost' END,
            cell_generation = 2, updated_at = clock_timestamp()
        WHERE r.run_id = p_run_id RETURNING * INTO run;
    END IF;

    IF (run.state = 'Running' OR (run.state = 'Unknown' AND NOT run.deadline_expired))
       AND run.job_condition = 'complete' THEN
        UPDATE public.workflow_runs r
        SET state = 'AwaitingOutput', unknown_reason = NULL,
            deadline_started_slot = public.workflow_clock_slot(wf.deadline_slot_ms),
            deadline_evaluated_slot = public.workflow_clock_slot(wf.deadline_slot_ms) - 1,
            deadline_prev_pair = false, updated_at = clock_timestamp()
        WHERE r.run_id = p_run_id RETURNING * INTO run;
    END IF;

    IF run.state IN ('AwaitingOutput', 'Unknown') AND run.job_condition = 'complete' THEN
        SELECT c.output_id, c.producer_succeeded INTO first_output, first_succeeded
        FROM public.workflow_run_first_contender(run) c;
        IF first_output IS NOT NULL AND first_succeeded THEN
            run := public.workflow_run_end(p_run_id, 'Succeeded', NULL, first_output);
            IF run.stage < wf.stage_count THEN
                SELECT * INTO stg FROM public.workflow_stages s
                WHERE s.workflow_id = run.workflow_id AND s.stage = run.stage + 1;
                INSERT INTO public.workflow_runs (tenant_id, workflow_id, stage, attempt, input_output_id,
                    environment_uid, component, cell_id, placement_epoch, reserved_cpu_millis, reserved_memory_bytes)
                VALUES (run.tenant_id, run.workflow_id, stg.stage, 1, first_output,
                    run.environment_uid, stg.component, run.cell_id, run.placement_epoch, stg.cpu_millis,
                    stg.memory_bytes);
            END IF;
        END IF;
    END IF;

    IF run.state IN ('Running', 'Unknown') AND run.job_condition = 'failed' THEN
        run := public.workflow_run_end(p_run_id, 'Failed', 'JobFailed', NULL);
    END IF;

    IF run.state = 'AwaitingOutput' AND run.deadline_expired
       AND NOT public.workflow_run_has_eligible(run)
       AND NOT EXISTS (SELECT 1 FROM public.workflow_run_intents i WHERE i.run_id = p_run_id AND i.state = 'open')
       AND NOT EXISTS (SELECT 1 FROM public.workflow_run_intents i
                       JOIN public.workflow_run_pods p ON p.run_id = i.run_id AND p.pod_uid = i.pod_uid
                       WHERE i.run_id = p_run_id AND p.state = 'admitted') THEN
        IF EXISTS (SELECT 1 FROM public.workflow_run_intents i
                   JOIN public.workflow_run_pods p ON p.run_id = i.run_id AND p.pod_uid = i.pod_uid
                   WHERE i.run_id = p_run_id AND p.state = 'lost') THEN
            UPDATE public.workflow_runs r
            SET state = 'Unknown', unknown_reason = 'EvidenceLost', cell_generation = 2,
                updated_at = clock_timestamp()
            WHERE r.run_id = p_run_id RETURNING * INTO run;
        ELSIF NOT EXISTS (SELECT 1 FROM public.workflow_run_intents i
                          JOIN public.workflow_run_pods p ON p.run_id = i.run_id AND p.pod_uid = i.pod_uid
                          WHERE i.run_id = p_run_id AND p.state NOT IN ('succeeded', 'failed')) THEN
            run := public.workflow_run_end(p_run_id, 'Failed', 'OutputDeadline', NULL);
        END IF;
    END IF;

    IF run.state = 'Cancelling' AND public.workflow_run_stopped(run) THEN
        run := public.workflow_run_end(p_run_id, 'Cancelled', NULL, NULL);
    END IF;

    -- The reservation goes back once the cell reported the stop (ReleaseNeedsStop), with no
    -- Job at the run's name (ReleaseNeedsNoJob) and the outcome of every pod the gate admitted
    -- (ReleaseNeedsOutcomes), each checked here apart from the cancel's.
    IF run.terminal_at IS NOT NULL AND run.reservation_released_at IS NULL
       AND run.cell_acked_generation = 2 AND run.name_empty
       AND NOT EXISTS (SELECT 1 FROM public.workflow_run_pods p WHERE p.run_id = p_run_id AND p.state = 'admitted') THEN
        UPDATE public.workflow_runs r SET reservation_released_at = clock_timestamp(), updated_at = clock_timestamp()
        WHERE r.run_id = p_run_id RETURNING * INTO run;
    END IF;
    RETURN run;
END
$$;

-- The owner ends a run held as Unknown as Failed (Resolve), only once nothing can still prove
-- a success: the outcome of every admitted pod is known (ResolveOutcomes), every upload intent
-- is resolved (ResolveIntents), and either the Job is Complete with no eligible output, or its
-- condition can no longer be read (ResolveCond). Otherwise LW005. Resolving again returns the
-- run.
CREATE FUNCTION workflow_run_resolve(p_tenant_id TEXT, p_run_id UUID)
RETURNS public.workflow_runs
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    run public.workflow_runs;
BEGIN
    IF num_nulls(p_tenant_id, p_run_id) > 0 THEN
        RAISE EXCEPTION 'workflow_run_resolve takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, NULL);
    IF run.tenant_id IS DISTINCT FROM p_tenant_id THEN
        RAISE EXCEPTION 'workflow run % is not in scope', p_run_id USING ERRCODE = 'LW003';
    END IF;
    IF run.state = 'Failed' AND run.failure_reason = 'Resolved' THEN
        RETURN run;
    END IF;
    IF run.state <> 'Unknown'
       OR EXISTS (SELECT 1 FROM public.workflow_run_pods p WHERE p.run_id = p_run_id AND p.state = 'admitted')
       OR EXISTS (SELECT 1 FROM public.workflow_run_intents i WHERE i.run_id = p_run_id AND i.state = 'open')
       OR (run.job_condition = 'complete' AND public.workflow_run_has_eligible(run))
       OR (run.job_condition = 'none' AND run.job_uid IS NOT NULL AND NOT run.condition_lost) THEN
        RAISE EXCEPTION 'workflow run % is % and may still prove a success', p_run_id, run.state USING ERRCODE = 'LW005';
    END IF;
    run := public.workflow_run_end(p_run_id, 'Failed', 'Resolved', NULL);
    RETURN public.workflow_run_decide(p_run_id);
END
$$;

REVOKE ALL ON FUNCTION workflow_run_first_contender(public.workflow_runs),
    workflow_run_has_eligible(public.workflow_runs), workflow_run_stopped(public.workflow_runs),
    workflow_run_end(UUID, TEXT, TEXT, UUID), workflow_run_decide(UUID), workflow_run_resolve(TEXT, UUID)
    FROM PUBLIC;

-- The serving roles execute the functions of their part: the request role starts, retries,
-- cancels and resolves under the tenant's scope; the worker role, which serves the cells'
-- agents, the start gate and the results service across tenants, pulls, acknowledges,
-- reports, admits, grants, records, seals, collects, probes, counts the deadline, and cancels
-- for the platform's own operations.
GRANT EXECUTE ON FUNCTION workflow_run_cancel(TEXT, UUID),
    workflow_run_cell_due(TEXT, INTEGER),
    workflow_run_cell_ack(TEXT, UUID, SMALLINT, TEXT),
    workflow_run_admit(UUID, TEXT, TEXT),
    workflow_run_cell_report(TEXT, UUID, SMALLINT, UUID, BIGINT, TEXT, TEXT, TEXT, TEXT, TEXT, BOOLEAN, TEXT[],
        TEXT[], TEXT[]),
    workflow_run_grant_upload(UUID, TEXT, TEXT),
    workflow_run_record_output(UUID, TEXT, TEXT, TEXT, TEXT, BIGINT, TEXT, BIGINT, TEXT),
    workflow_run_may_seal(UUID, TEXT), workflow_run_seal(UUID, TEXT),
    workflow_run_collect_output(UUID), workflow_results_probe(), workflow_run_tick_deadline(UUID)
    TO loop_runtime_worker;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'GRANT EXECUTE ON FUNCTION '
             || 'workflow_start(TEXT, UUID, UUID, TEXT, BIGINT, TEXT[], INTEGER[], BIGINT[], BIGINT[], BYTEA[], '
             || 'INTEGER, INTEGER, INTEGER, INTEGER), '
             || 'workflow_retry(TEXT, UUID, UUID, TEXT, INTEGER), '
             || 'workflow_run_cancel(TEXT, UUID), workflow_run_resolve(TEXT, UUID) TO loop_runtime_api';
    END IF;
END
$$;

COMMIT;
