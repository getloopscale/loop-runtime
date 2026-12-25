-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Single executions of agentic workflows: what the cell tells the API. The agent of the cell
-- pulls the runs it must still write, acknowledges what it wrote and reports what it
-- observes; the start gate of each pod asks the API before the program runs
-- (WorkflowRun.tla, RunCommands.tla).
--
-- The commands (RunCommands.tla). A run's cell_generation is what the cell must hold: 1 the
-- WorkflowRun, 2 the run stopped. The agent's writes are idempotent (a deterministic name, a
-- stop that stays set), so the agent acknowledges the generation it wrote instead of holding
-- a claim, and a run stays due until its acknowledgement arrives, with no limit on the
-- attempts (OutboxUntilAck). Every report names the generation the agent had applied when it
-- observed the run. A report of a generation not yet acknowledged is answered "ahead" and
-- leaves no state: the agent reports its latest fact again until it is accepted
-- (AheadReReported). A report of a generation older than an accepted one is ignored
-- (StaleIgnored).
--
-- The functions raise these errors:
--   LW003 the run is not in the reporting cell
--   LW004 a report contradicts a recorded fact
--   LW006 a NULL or invalid argument

BEGIN;

-- The runs of a cell whose current generation the agent has not acknowledged, oldest first,
-- with what the agent needs to write them.
CREATE FUNCTION workflow_run_cell_due(p_cell_id TEXT, p_batch INTEGER)
RETURNS TABLE (run_id UUID, tenant_id TEXT, workflow_id UUID, stage INTEGER, attempt INTEGER,
    environment_uid UUID, component TEXT, cell_generation SMALLINT, active_deadline_seconds INTEGER,
    deadline_slot_ms INTEGER, snapshot BYTEA, snapshot_digest TEXT, input_object_key TEXT,
    input_object_version TEXT, input_digest TEXT)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_cell_due');
    IF num_nulls(p_cell_id, p_batch) > 0 OR p_batch NOT BETWEEN 1 AND 1000 THEN
        RAISE EXCEPTION 'workflow_run_cell_due takes a cell and a batch of 1 to 1000' USING ERRCODE = 'LW006';
    END IF;
    RETURN QUERY
    SELECT r.run_id, r.tenant_id, r.workflow_id, r.stage, r.attempt, r.environment_uid, r.component,
        r.cell_generation, s.active_deadline_seconds, w.deadline_slot_ms, s.snapshot, s.snapshot_digest,
        o.object_key, o.object_version, o.digest
    FROM public.workflow_runs r
    JOIN public.workflows w ON w.workflow_id = r.workflow_id
    JOIN public.workflow_stages s ON s.workflow_id = r.workflow_id AND s.stage = r.stage
    LEFT JOIN public.workflow_run_outputs o ON o.output_id = r.input_output_id
    WHERE r.cell_id = p_cell_id AND r.cell_acked_generation < r.cell_generation
    ORDER BY r.created_at, r.run_id
    LIMIT p_batch;
END
$$;

-- The agent wrote generation p_generation of the run (the WorkflowRun, or its stop) and
-- read back the WorkflowRun with UID p_workflow_run_uid. A stop written by the run's label
-- when the WorkflowRun is gone carries no UID. The first UID binds; another one later is an
-- integrity error (LW004). Returns the run.
CREATE FUNCTION workflow_run_cell_ack(p_cell_id TEXT, p_run_id UUID, p_generation SMALLINT, p_workflow_run_uid TEXT)
RETURNS public.workflow_runs
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    run public.workflow_runs;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_cell_ack');
    IF num_nulls(p_cell_id, p_run_id, p_generation) > 0 THEN
        RAISE EXCEPTION 'workflow_run_cell_ack takes no NULL argument but the WorkflowRun UID'
            USING ERRCODE = 'LW006';
    END IF;
    IF (p_generation = 1 AND p_workflow_run_uid IS NULL)
       OR (p_workflow_run_uid IS NOT NULL AND octet_length(p_workflow_run_uid) NOT BETWEEN 1 AND 128) THEN
        RAISE EXCEPTION 'a WorkflowRun UID is 1 to 128 bytes, and the create carries one' USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, p_cell_id);
    IF p_generation < 1 OR p_generation > run.cell_generation THEN
        RAISE EXCEPTION 'workflow run % asks for generation %, not %', p_run_id, run.cell_generation, p_generation
            USING ERRCODE = 'LW006';
    END IF;
    IF p_workflow_run_uid IS NOT NULL AND run.workflow_run_uid IS NOT NULL
       AND run.workflow_run_uid <> p_workflow_run_uid THEN
        RAISE EXCEPTION 'workflow run % is bound to WorkflowRun %, not %', p_run_id, run.workflow_run_uid,
            p_workflow_run_uid USING ERRCODE = 'LW004';
    END IF;
    UPDATE public.workflow_runs r
    SET workflow_run_uid = coalesce(r.workflow_run_uid, p_workflow_run_uid),
        cell_acked_generation = greatest(r.cell_acked_generation, p_generation),
        updated_at = clock_timestamp()
    WHERE r.run_id = p_run_id;
    RETURN public.workflow_run_decide(p_run_id);
END
$$;

-- The start gate (AdmitCommit, StartGate): a created pod of Job p_job_uid asks before it runs
-- the program, and the API records its answer before it sends it. It admits a pod of a run
-- Pending, binding the pod's Job and moving the run to Running, or of a run Running with that
-- Job bound (GateChecksJob). Anything else is refused and records nothing: the pod exits
-- without running the program. A pod that asks again gets the same rule applied to the run as
-- it is now. Returns whether the pod may run.
CREATE FUNCTION workflow_run_admit(p_run_id UUID, p_job_uid TEXT, p_pod_uid TEXT)
RETURNS BOOLEAN
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    run public.workflow_runs;
    known public.workflow_run_pods;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_admit');
    IF num_nulls(p_run_id, p_job_uid, p_pod_uid) > 0
       OR octet_length(p_job_uid) NOT BETWEEN 1 AND 128 OR octet_length(p_pod_uid) NOT BETWEEN 1 AND 128 THEN
        RAISE EXCEPTION 'workflow_run_admit takes a run, a Job UID and a pod UID of 1 to 128 bytes'
            USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, NULL);
    SELECT * INTO known FROM public.workflow_run_pods p WHERE p.run_id = p_run_id AND p.pod_uid = p_pod_uid;
    IF FOUND AND (known.state <> 'admitted' OR known.job_uid <> p_job_uid) THEN
        RETURN false;
    END IF;
    IF run.state = 'Pending' AND NOT run.run_gone THEN
        UPDATE public.workflow_runs r SET job_uid = p_job_uid, state = 'Running', updated_at = clock_timestamp()
        WHERE r.run_id = p_run_id RETURNING * INTO run;
    ELSIF NOT (run.state = 'Running' AND run.job_uid = p_job_uid) THEN
        RETURN false;
    END IF;
    INSERT INTO public.workflow_run_pods (run_id, pod_uid, tenant_id, job_uid)
    VALUES (p_run_id, p_pod_uid, run.tenant_id, p_job_uid)
    ON CONFLICT DO NOTHING;
    RETURN true;
END
$$;

-- The cell's report of a run (Bind, ObservePod, ObserveCond and the facts Lost and the stop
-- read), made after the agent applied generation p_generation, with an identity of its own
-- (p_report_id) and the slot of the agent's clock it was made in (p_stamp_slot):
--   p_workflow_run_uid   the UID of the run's WorkflowRun, NULL when it is gone
--   p_persisted_job_uid  the Job UID the WorkflowRun persisted, NULL before it has one
--   p_job_at_name        the UID of the Job at the run's name, NULL when there is none
--   p_job_condition      a terminal condition of Job p_condition_of, read from the Job or
--                        from the WorkflowRun's status
--   p_condition_lost     the bound Job is gone and no WorkflowRun status holds its condition
--   p_pod_*              the final phase of pods of the run, or "lost" for a pod whose node
--                        was fenced before the kubelet reported one
-- Each fact is recorded once; a fact that contradicts a recorded one raises LW004, and a pod
-- the gate never admitted is not recorded (it never ran the program). Then the run is
-- decided. Returns "accepted", "ahead" (the generation is not acknowledged yet; nothing was
-- recorded) or "stale" (an older generation than an accepted report; nothing was recorded).
CREATE FUNCTION workflow_run_cell_report(p_cell_id TEXT, p_run_id UUID, p_generation SMALLINT, p_report_id UUID,
    p_stamp_slot BIGINT, p_workflow_run_uid TEXT, p_persisted_job_uid TEXT, p_job_at_name TEXT,
    p_job_condition TEXT, p_condition_of TEXT, p_condition_lost BOOLEAN, p_pod_uids TEXT[], p_pod_jobs TEXT[],
    p_pod_outcomes TEXT[])
RETURNS TEXT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    run public.workflow_runs;
    wf public.workflows;
    known public.workflow_run_pods;
    i INTEGER;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_cell_report');
    IF num_nulls(p_cell_id, p_run_id, p_generation, p_report_id, p_stamp_slot, p_job_condition, p_condition_lost,
                 p_pod_uids, p_pod_jobs, p_pod_outcomes) > 0 THEN
        RAISE EXCEPTION 'workflow_run_cell_report takes no NULL argument but the UIDs' USING ERRCODE = 'LW006';
    END IF;
    IF p_generation NOT IN (1, 2) OR p_job_condition NOT IN ('none', 'complete', 'failed')
       OR (p_job_condition <> 'none') <> (p_condition_of IS NOT NULL)
       OR (p_condition_lost AND p_job_condition <> 'none')
       OR cardinality(p_pod_uids) IS DISTINCT FROM cardinality(p_pod_outcomes)
       OR cardinality(p_pod_uids) IS DISTINCT FROM cardinality(p_pod_jobs)
       OR array_position(p_pod_uids, NULL) IS NOT NULL OR array_position(p_pod_jobs, NULL) IS NOT NULL
       OR array_position(p_pod_outcomes, NULL) IS NOT NULL
       OR EXISTS (SELECT 1 FROM unnest(p_pod_outcomes) o WHERE o NOT IN ('succeeded', 'failed', 'lost'))
       OR EXISTS (SELECT 1 FROM unnest(p_pod_uids || p_pod_jobs) u WHERE octet_length(u) NOT BETWEEN 1 AND 128)
       OR EXISTS (SELECT 1 FROM unnest(ARRAY[p_workflow_run_uid, p_persisted_job_uid, p_job_at_name, p_condition_of]) u
                  WHERE u IS NOT NULL AND octet_length(u) NOT BETWEEN 1 AND 128) THEN
        RAISE EXCEPTION 'workflow_run_cell_report: a malformed report of run %', p_run_id USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, p_cell_id);
    IF p_generation > run.cell_generation THEN
        RAISE EXCEPTION 'workflow run % has no generation % yet', p_run_id, p_generation USING ERRCODE = 'LW006';
    END IF;
    IF p_generation > run.cell_acked_generation THEN
        RETURN 'ahead';
    END IF;
    IF p_generation < run.reported_generation THEN
        RETURN 'stale';
    END IF;
    IF p_workflow_run_uid IS NOT NULL AND run.workflow_run_uid IS NOT NULL
       AND run.workflow_run_uid <> p_workflow_run_uid THEN
        RAISE EXCEPTION 'workflow run % is bound to WorkflowRun %, the report came from %', p_run_id,
            run.workflow_run_uid, p_workflow_run_uid USING ERRCODE = 'LW004';
    END IF;

    -- Bind: only a run Pending binds the Job its WorkflowRun persisted; a run in Cancelling
    -- binds none, and what decides it is the cell's stop.
    IF p_persisted_job_uid IS NOT NULL AND run.job_uid IS NOT NULL AND run.job_uid <> p_persisted_job_uid THEN
        RAISE EXCEPTION 'workflow run % is bound to Job %, its WorkflowRun persisted %', p_run_id, run.job_uid,
            p_persisted_job_uid USING ERRCODE = 'LW004';
    END IF;
    IF p_persisted_job_uid IS NOT NULL AND run.job_uid IS NULL AND run.state = 'Pending' THEN
        UPDATE public.workflow_runs r SET job_uid = p_persisted_job_uid, state = 'Running'
        WHERE r.run_id = p_run_id RETURNING * INTO run;
    END IF;

    IF p_job_condition <> 'none' AND run.job_uid IS NOT NULL THEN
        IF p_condition_of <> run.job_uid THEN
            RAISE EXCEPTION 'workflow run % is bound to Job %, the condition is of %', p_run_id, run.job_uid,
                p_condition_of USING ERRCODE = 'LW004';
        END IF;
        IF run.job_condition <> 'none' AND run.job_condition <> p_job_condition THEN
            RAISE EXCEPTION 'Job % of run % was %, the report says %', run.job_uid, p_run_id, run.job_condition,
                p_job_condition USING ERRCODE = 'LW004';
        END IF;
    END IF;
    IF p_condition_lost AND p_persisted_job_uid IS NOT NULL AND p_job_at_name IS NOT DISTINCT FROM p_persisted_job_uid THEN
        RAISE EXCEPTION 'workflow run %: the report shows the Job it says is lost at the run''s name', p_run_id
            USING ERRCODE = 'LW006';
    END IF;
    UPDATE public.workflow_runs r
    SET run_gone = r.run_gone OR p_workflow_run_uid IS NULL,
        -- GoneNeedsAdopted: only a report made once the WorkflowRun persisted the bound Job, or
        -- was deleted, shows the bound Job gone; one made before says nothing of it.
        job_gone = r.job_gone OR (r.job_uid IS NOT NULL AND p_job_at_name IS DISTINCT FROM r.job_uid
                                  AND (p_persisted_job_uid IS NOT DISTINCT FROM r.job_uid
                                       OR p_workflow_run_uid IS NULL)),
        -- LostIsFinal: a condition that arrives once its loss was recorded is ignored.
        job_condition = CASE WHEN r.job_uid IS NOT NULL AND r.job_condition = 'none' AND NOT r.condition_lost
                             THEN p_job_condition ELSE r.job_condition END,
        -- The loss of the bound Job's condition counts from a report that shows that Job gone,
        -- and only while no condition was read: a condition read before stays the source.
        condition_lost = r.condition_lost
            OR (p_condition_lost AND r.job_uid IS NOT NULL AND r.job_condition = 'none'
                AND p_job_at_name IS DISTINCT FROM r.job_uid
                AND (p_persisted_job_uid IS NOT DISTINCT FROM r.job_uid OR p_workflow_run_uid IS NULL)),
        -- EmptyNeedsStop: only a report made after the stop counts, and the latest one decides.
        name_empty = CASE WHEN p_generation = 2 THEN p_job_at_name IS NULL ELSE r.name_empty END,
        reported_generation = p_generation,
        updated_at = clock_timestamp()
    WHERE r.run_id = p_run_id;

    FOR i IN 1 .. cardinality(p_pod_uids) LOOP
        SELECT * INTO known FROM public.workflow_run_pods p WHERE p.run_id = p_run_id AND p.pod_uid = p_pod_uids[i];
        CONTINUE WHEN NOT FOUND;
        IF known.job_uid <> p_pod_jobs[i] OR (known.state <> 'admitted' AND known.state <> p_pod_outcomes[i]) THEN
            RAISE EXCEPTION 'pod % of run % was % of Job %, the report says % of Job %', p_pod_uids[i], p_run_id,
                known.state, known.job_uid, p_pod_outcomes[i], p_pod_jobs[i] USING ERRCODE = 'LW004';
        END IF;
        IF known.state = 'admitted' THEN
            UPDATE public.workflow_run_pods p SET state = p_pod_outcomes[i], ended_at = clock_timestamp()
            WHERE p.run_id = p_run_id AND p.pod_uid = p_pod_uids[i];
        END IF;
    END LOOP;

    run := public.workflow_run_decide(p_run_id);
    -- The deadline counts slots in which reports of the cell arrived (RunDeadline.tla), while
    -- it has not run out. Once it ran out, or the run left AwaitingOutput, nothing reads the
    -- arrivals again: they go, with the reports they used. Every run ends with the cell's
    -- report of the stop, so none outlives it.
    IF run.state = 'AwaitingOutput' AND NOT run.deadline_expired THEN
        SELECT * INTO wf FROM public.workflows w WHERE w.workflow_id = run.workflow_id;
        INSERT INTO public.workflow_run_report_arrivals (run_id, report_id, stamp_slot, arrived_slot)
        VALUES (p_run_id, p_report_id, p_stamp_slot, public.workflow_clock_slot(wf.deadline_slot_ms))
        ON CONFLICT DO NOTHING;
    ELSE
        DELETE FROM public.workflow_run_report_arrivals a WHERE a.run_id = p_run_id;
        DELETE FROM public.workflow_run_reports_used u WHERE u.run_id = p_run_id;
    END IF;
    RETURN 'accepted';
END
$$;

REVOKE ALL ON FUNCTION workflow_run_cell_due(TEXT, INTEGER),
    workflow_run_cell_ack(TEXT, UUID, SMALLINT, TEXT),
    workflow_run_admit(UUID, TEXT, TEXT),
    workflow_run_cell_report(TEXT, UUID, SMALLINT, UUID, BIGINT, TEXT, TEXT, TEXT, TEXT, TEXT, BOOLEAN, TEXT[],
        TEXT[], TEXT[])
    FROM PUBLIC;

COMMIT;
