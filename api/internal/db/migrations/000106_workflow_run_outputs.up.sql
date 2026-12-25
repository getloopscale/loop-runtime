-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Single executions of agentic workflows: the results service and the output deadline
-- (WorkflowRun.tla for the intents, the records and the seal; RunDeadline.tla for the clock).
--
-- Outputs. The results service records a durable upload intent before it hands out an
-- authorization (Grant). Whoever holds the authorization may PUT, more than once and at any
-- later time, with a conditional create of the attempt's own key. The service records what
-- the key holds (RecordOutput), or takes the empty key with a conditional create of its own
-- and then marks the intent sealed (SealSend, SealMark). It may stop between any two steps,
-- and it reconciles by reading the key. A key, once taken, never empties: the collection
-- replaces a losing output with a tombstone and keeps the winner a successor reads.
--
-- The deadline. It counts slots of the workflow's deadline_slot_ms on the database's clock,
-- from the slot in which the run became AwaitingOutput. The evaluation of a slot counts it
-- when, in that slot, a report of the cell made in that slot or the one before arrived
-- (FreshCheck) and that no earlier slot used (ReportOnce), a probe of the results service
-- completed, and the slot before had the same (GapResets). The first such slot after the
-- start or after a gap counts zero, and a slot nobody evaluated in time is a gap.
--
-- The functions raise these errors:
--   LW003 the run is not in the caller's scope
--   LW004 an output contradicts a recorded one
--   LW005 the run's state does not allow the transition
--   LW006 a NULL or invalid argument

BEGIN;

-- The slot of the database's clock, for slots of p_slot_ms.
CREATE FUNCTION workflow_clock_slot(p_slot_ms INTEGER)
RETURNS BIGINT
LANGUAGE sql VOLATILE
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT floor(extract(epoch FROM clock_timestamp()) * 1000 / p_slot_ms)::BIGINT
$$;

-- Whether the key of pod p_pod_uid can no longer serve its run (KeyOfNoUse): the deadline ran
-- out, the run is cancelling or ended, or it is held as Unknown with its Job's condition lost.
CREATE FUNCTION workflow_run_key_of_no_use(run public.workflow_runs)
RETURNS BOOLEAN
LANGUAGE sql STABLE
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT run.deadline_expired
        OR run.state IN ('Cancelling', 'Succeeded', 'Failed', 'Cancelled')
        OR (run.state = 'Unknown' AND run.job_condition = 'none' AND run.condition_lost)
$$;

-- Whether the results service may give pod p_pod_uid of Job p_job_uid an upload
-- authorization for run p_run_id, recording the intent first. Only for a run Running or
-- AwaitingOutput (CancelBlocksGrant), and only for a pod the gate admitted whose outcome is
-- not known yet (GrantNeedsAdmitted). An open intent may be renewed; a resolved one is not.
CREATE FUNCTION workflow_run_grant_upload(p_run_id UUID, p_job_uid TEXT, p_pod_uid TEXT)
RETURNS BOOLEAN
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    run public.workflow_runs;
    known public.workflow_run_intents;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_grant_upload');
    IF num_nulls(p_run_id, p_job_uid, p_pod_uid) > 0 THEN
        RAISE EXCEPTION 'workflow_run_grant_upload takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, NULL);
    IF run.state NOT IN ('Running', 'AwaitingOutput')
       OR NOT EXISTS (SELECT 1 FROM public.workflow_run_pods p
                      WHERE p.run_id = p_run_id AND p.pod_uid = p_pod_uid AND p.job_uid = p_job_uid
                        AND p.state = 'admitted') THEN
        RETURN false;
    END IF;
    SELECT * INTO known FROM public.workflow_run_intents i WHERE i.run_id = p_run_id AND i.pod_uid = p_pod_uid;
    IF FOUND THEN
        RETURN known.state = 'open';
    END IF;
    INSERT INTO public.workflow_run_intents (run_id, pod_uid, tenant_id) VALUES (p_run_id, p_pod_uid, run.tenant_id);
    RETURN true;
END
$$;

-- The results service read back the object a producer wrote under its own key, under an open
-- intent. The outputs of a run are recorded in order (SuccessFirstRecorded). Recording the
-- same object again returns the same output; a different object for the same pod or key
-- raises LW004. Returns the output's ID, and decides the run.
CREATE FUNCTION workflow_run_record_output(p_run_id UUID, p_job_uid TEXT, p_pod_uid TEXT, p_object_key TEXT,
    p_object_version TEXT, p_size_bytes BIGINT, p_digest TEXT, p_declared_size BIGINT, p_declared_digest TEXT)
RETURNS UUID
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    run public.workflow_runs;
    o public.workflow_run_outputs;
    intent_state TEXT;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_record_output');
    IF num_nulls(p_run_id, p_job_uid, p_pod_uid, p_object_key, p_object_version, p_size_bytes, p_digest,
                 p_declared_size, p_declared_digest) > 0 THEN
        RAISE EXCEPTION 'workflow_run_record_output takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, NULL);
    SELECT * INTO o FROM public.workflow_run_outputs x
    WHERE (x.run_id = p_run_id AND x.pod_uid = p_pod_uid) OR x.object_key = p_object_key;
    IF FOUND THEN
        IF (o.run_id, o.job_uid, o.pod_uid, o.object_key, o.object_version, o.size_bytes, o.digest,
            o.declared_size, o.declared_digest)
           IS DISTINCT FROM
           (p_run_id, p_job_uid, p_pod_uid, p_object_key, p_object_version, p_size_bytes, p_digest,
            p_declared_size, p_declared_digest) THEN
            RAISE EXCEPTION 'pod % of run % recorded another output', p_pod_uid, p_run_id USING ERRCODE = 'LW004';
        END IF;
        RETURN o.output_id;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM public.workflow_run_pods p
                   WHERE p.run_id = p_run_id AND p.pod_uid = p_pod_uid AND p.job_uid = p_job_uid) THEN
        RAISE EXCEPTION 'pod % of Job % was not admitted to run %', p_pod_uid, p_job_uid, p_run_id
            USING ERRCODE = 'LW004';
    END IF;
    SELECT i.state INTO intent_state FROM public.workflow_run_intents i
    WHERE i.run_id = p_run_id AND i.pod_uid = p_pod_uid;
    IF intent_state IS DISTINCT FROM 'open' THEN
        RAISE EXCEPTION 'pod % of run % holds no open upload intent', p_pod_uid, p_run_id USING ERRCODE = 'LW005';
    END IF;
    INSERT INTO public.workflow_run_outputs (run_id, tenant_id, job_uid, pod_uid, object_key, object_version,
        size_bytes, digest, declared_size, declared_digest)
    VALUES (p_run_id, run.tenant_id, p_job_uid, p_pod_uid, p_object_key, p_object_version, p_size_bytes,
        p_digest, p_declared_size, p_declared_digest)
    RETURNING * INTO o;
    UPDATE public.workflow_run_intents i SET state = 'recorded', resolved_at = clock_timestamp()
    WHERE i.run_id = p_run_id AND i.pod_uid = p_pod_uid;
    PERFORM public.workflow_run_decide(p_run_id);
    RETURN o.output_id;
END
$$;

-- Whether the results service may take the empty key of pod p_pod_uid with its own
-- conditional create (SealSend): the intent is open, nothing was recorded for the pod, and
-- the pod's outcome is known; for a producer that succeeded, only once its run can no longer
-- use the key (SealWaitsDeadline).
CREATE FUNCTION workflow_run_seal_allowed(run public.workflow_runs, p_pod_uid TEXT)
RETURNS BOOLEAN
LANGUAGE sql STABLE
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT EXISTS (
        SELECT 1 FROM public.workflow_run_intents i
        JOIN public.workflow_run_pods p ON p.run_id = i.run_id AND p.pod_uid = i.pod_uid
        WHERE i.run_id = run.run_id AND i.pod_uid = p_pod_uid AND i.state = 'open'
          AND p.state IN ('succeeded', 'failed', 'lost')
          AND (p.state <> 'succeeded' OR public.workflow_run_key_of_no_use(run)))
$$;

-- Asks whether the results service may send its own conditional create of the key
-- (workflow_run_may_seal), and records that its create holds the key (workflow_run_seal).
-- workflow_run_seal raises LW005 when the seal is not allowed; sealing again returns.
CREATE FUNCTION workflow_run_may_seal(p_run_id UUID, p_pod_uid TEXT)
RETURNS BOOLEAN
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    run public.workflow_runs;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_may_seal');
    IF num_nulls(p_run_id, p_pod_uid) > 0 THEN
        RAISE EXCEPTION 'workflow_run_may_seal takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, NULL);
    RETURN public.workflow_run_seal_allowed(run, p_pod_uid);
END
$$;

CREATE FUNCTION workflow_run_seal(p_run_id UUID, p_pod_uid TEXT)
RETURNS VOID
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    run public.workflow_runs;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_seal');
    IF num_nulls(p_run_id, p_pod_uid) > 0 THEN
        RAISE EXCEPTION 'workflow_run_seal takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, NULL);
    IF EXISTS (SELECT 1 FROM public.workflow_run_intents i
               WHERE i.run_id = p_run_id AND i.pod_uid = p_pod_uid AND i.state = 'sealed') THEN
        RETURN;
    END IF;
    IF NOT public.workflow_run_seal_allowed(run, p_pod_uid) THEN
        RAISE EXCEPTION 'the key of pod % of run % may not be sealed', p_pod_uid, p_run_id USING ERRCODE = 'LW005';
    END IF;
    UPDATE public.workflow_run_intents i SET state = 'sealed', resolved_at = clock_timestamp()
    WHERE i.run_id = p_run_id AND i.pod_uid = p_pod_uid;
    PERFORM public.workflow_run_decide(p_run_id);
END
$$;

-- Whether the results service may replace output p_output_id with a tombstone, and marks it
-- collected: only after its run's terminal, never the winner, and never the input of another
-- run (KeepWinner). Collecting again returns true.
CREATE FUNCTION workflow_run_collect_output(p_output_id UUID)
RETURNS BOOLEAN
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    o public.workflow_run_outputs;
    run public.workflow_runs;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_collect_output');
    IF p_output_id IS NULL THEN
        RAISE EXCEPTION 'workflow_run_collect_output takes an output' USING ERRCODE = 'LW006';
    END IF;
    SELECT * INTO o FROM public.workflow_run_outputs x WHERE x.output_id = p_output_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'output % is not in scope', p_output_id USING ERRCODE = 'LW003';
    END IF;
    run := public.workflow_run_lock(o.run_id, NULL);
    -- Read again under the run's lock: a concurrent collection may have marked it since.
    SELECT * INTO o FROM public.workflow_run_outputs x WHERE x.output_id = p_output_id;
    IF o.collected_at IS NOT NULL THEN
        RETURN true;
    END IF;
    IF run.terminal_at IS NULL OR run.winner_output_id IS NOT DISTINCT FROM p_output_id
       OR EXISTS (SELECT 1 FROM public.workflow_runs r WHERE r.input_output_id = p_output_id) THEN
        RETURN false;
    END IF;
    UPDATE public.workflow_run_outputs x SET collected_at = clock_timestamp() WHERE x.output_id = p_output_id;
    RETURN true;
END
$$;

-- A probe of the results service completed (Probe): it read the store and now writes this.
-- Probes older than a day count for no slot any more and are removed.
CREATE FUNCTION workflow_results_probe()
RETURNS VOID
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_results_probe');
    INSERT INTO public.workflow_results_probes (probed_at) VALUES (clock_timestamp()) ON CONFLICT DO NOTHING;
    DELETE FROM public.workflow_results_probes p WHERE p.probed_at < clock_timestamp() - interval '1 day';
END
$$;

-- Evaluates the output deadline of a run in AwaitingOutput for the last slot that ended
-- (EndSlot), once: called again in the same slot, it changes nothing. Slots between the last
-- evaluated one and that one were not evaluated and are a gap. Then decides the run, so a run
-- whose deadline ran out fails, or is held as Unknown, in the same transaction. Returns the
-- run.
CREATE FUNCTION workflow_run_tick_deadline(p_run_id UUID)
RETURNS public.workflow_runs
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    run public.workflow_runs;
    wf public.workflows;
    x BIGINT;
    prev_pair BOOLEAN;
    fresh_reports UUID[];
    probed BOOLEAN;
    pair BOOLEAN;
    counts BOOLEAN;
    expired BOOLEAN;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_tick_deadline');
    IF p_run_id IS NULL THEN
        RAISE EXCEPTION 'workflow_run_tick_deadline takes a run' USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, NULL);
    IF run.state <> 'AwaitingOutput' OR run.deadline_expired THEN
        RETURN public.workflow_run_decide(p_run_id);
    END IF;
    SELECT * INTO wf FROM public.workflows w WHERE w.workflow_id = run.workflow_id;
    x := public.workflow_clock_slot(wf.deadline_slot_ms) - 1;
    IF x <= run.deadline_evaluated_slot THEN
        RETURN run;
    END IF;
    prev_pair := run.deadline_prev_pair AND x = run.deadline_evaluated_slot + 1;
    SELECT coalesce(array_agg(DISTINCT a.report_id), '{}') INTO fresh_reports
    FROM public.workflow_run_report_arrivals a
    WHERE a.run_id = p_run_id AND a.arrived_slot = x
      AND a.stamp_slot + 1 >= x AND a.stamp_slot <= x
      AND NOT EXISTS (SELECT 1 FROM public.workflow_run_reports_used u
                      WHERE u.run_id = p_run_id AND u.report_id = a.report_id)
      -- OneReportPerSlot: a report stamped like one already used is taken for it.
      AND NOT EXISTS (SELECT 1 FROM public.workflow_run_reports_used u
                      WHERE u.run_id = p_run_id AND u.stamp_slot = a.stamp_slot);
    probed := EXISTS (SELECT 1 FROM public.workflow_results_probes p
                      WHERE p.probed_at >= to_timestamp(x * wf.deadline_slot_ms / 1000.0)
                        AND p.probed_at < to_timestamp((x + 1) * wf.deadline_slot_ms / 1000.0));
    pair := cardinality(fresh_reports) > 0 AND probed;
    counts := pair AND prev_pair;
    INSERT INTO public.workflow_run_reports_used (run_id, report_id, stamp_slot, used_in_slot)
    SELECT p_run_id, a.report_id, max(a.stamp_slot), x FROM public.workflow_run_report_arrivals a
    WHERE a.run_id = p_run_id AND a.arrived_slot = x AND a.report_id = ANY (fresh_reports)
    GROUP BY a.report_id
    ON CONFLICT DO NOTHING;
    UPDATE public.workflow_runs r
    SET deadline_evaluated_slot = x, deadline_prev_pair = pair,
        deadline_credit = r.deadline_credit + CASE WHEN counts THEN 1 ELSE 0 END,
        deadline_expired = r.deadline_credit + CASE WHEN counts THEN 1 ELSE 0 END >= wf.output_deadline_slots,
        updated_at = clock_timestamp()
    WHERE r.run_id = p_run_id;
    -- Once the deadline ran out no slot is evaluated again, and its rows all go.
    expired := run.deadline_credit + CASE WHEN counts THEN 1 ELSE 0 END >= wf.output_deadline_slots;
    DELETE FROM public.workflow_run_report_arrivals a WHERE a.run_id = p_run_id AND (a.arrived_slot <= x OR expired);
    DELETE FROM public.workflow_run_reports_used u WHERE u.run_id = p_run_id AND (u.stamp_slot + 1 < x OR expired);
    RETURN public.workflow_run_decide(p_run_id);
END
$$;

REVOKE ALL ON FUNCTION workflow_clock_slot(INTEGER), workflow_run_key_of_no_use(public.workflow_runs),
    workflow_run_grant_upload(UUID, TEXT, TEXT),
    workflow_run_record_output(UUID, TEXT, TEXT, TEXT, TEXT, BIGINT, TEXT, BIGINT, TEXT),
    workflow_run_seal_allowed(public.workflow_runs, TEXT), workflow_run_may_seal(UUID, TEXT),
    workflow_run_seal(UUID, TEXT), workflow_run_collect_output(UUID), workflow_results_probe(),
    workflow_run_tick_deadline(UUID)
    FROM PUBLIC;

COMMIT;
