-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Single executions of agentic workflows: the owner's requests (RunCommands.tla for the
-- identity of a request and the placement of a retry, WorkflowRun.tla for when a retry and a
-- cancellation are allowed).
--
-- A request is identified by its environment, operation ID and component (a start's first
-- stage, a retry's stage) and carries a digest of its content. The first one creates; a later one with the same digest gets the same run back
-- (replayed), and one with another digest is refused (LW002). Two requests with one identity
-- may run at once: each reads, takes the advisory lock of the identity, and reads again under
-- the lock before it inserts (ReplayRecheck). The lock covers only that re-read and the
-- write, never a call to the network or a wait on the cell, and is waited for at most
-- workflow_request_lock's lock_timeout: past it the request gets LW009, which the API answers
-- with 503 and Retry-After.
--
-- The functions raise these errors:
--   LW001 the environment is not live in the caller's scope
--   LW002 the operation ID already recorded another request
--   LW003 the run is not in the caller's scope, or not in the reporting cell
--   LW005 the run's state does not allow the transition
--   LW006 a NULL or invalid argument
--   LW007 the previous attempt has not ended without success, still holds its capacity, or
--         was retried already
--   LW008 the tenant's plan allows no more open workflows
--   LW009 another request holds the lock of the identity or of the tenant's capacity
--   LW010 the environment's placement moved since the previous attempt
--   LD020 the environment left Serving after a database restore (000104): no run starts
--         or is retried, and no run ends, until its recovery ends
--
-- The re-reads under a lock see what the request that held the lock committed only in READ
-- COMMITTED, where each statement takes a new snapshot: workflow_start and workflow_retry
-- refuse any other isolation level (LW006). Each lock is waited for at most the function's
-- lock_timeout, per acquisition. A transaction that makes more than one request can deadlock
-- with another; PostgreSQL rolls one of them back (40P01), and the store answers it as busy.

BEGIN;

-- Takes the advisory lock named p_key for the rest of the transaction, waiting at most the
-- function's lock_timeout. That bound is the budget of a request behind another one with the
-- same identity: it raises LW009 instead of waiting longer.
CREATE FUNCTION workflow_request_lock(p_key TEXT)
RETURNS VOID
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
SET lock_timeout = '2s'
AS $$
BEGIN
    BEGIN
        PERFORM pg_advisory_xact_lock(hashtextextended(p_key, 0));
    EXCEPTION WHEN lock_not_available THEN
        RAISE EXCEPTION 'another request holds %; try again', p_key USING ERRCODE = 'LW009';
    END;
END
$$;

-- Locks the workflow of a run and then the run, the order every function takes, and returns
-- the run. Raises LW003 when the run is not visible to the caller or, for a cell, is not in
-- that cell.
CREATE FUNCTION workflow_run_lock(p_run_id UUID, p_cell_id TEXT)
RETURNS public.workflow_runs
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    wf_id UUID;
    env_uid UUID;
    run public.workflow_runs;
BEGIN
    SELECT r.workflow_id, r.environment_uid INTO wf_id, env_uid FROM public.workflow_runs r WHERE r.run_id = p_run_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'workflow run % is not in scope', p_run_id USING ERRCODE = 'LW003';
    END IF;
    -- The environment's row before the run's, as the delivery functions that lock it and
    -- then cancel its runs, and FOR KEY SHARE, which a restore's EXCLUSIVE lock on the
    -- environments waits for: a decision either commits before a restore or reads the
    -- recovery mode it left (workflow_run_end).
    PERFORM 1 FROM public.delivery_environments e WHERE e.environment_uid = env_uid FOR KEY SHARE;
    PERFORM 1 FROM public.workflows w WHERE w.workflow_id = wf_id FOR NO KEY UPDATE;
    SELECT * INTO run FROM public.workflow_runs r WHERE r.run_id = p_run_id FOR NO KEY UPDATE;
    IF p_cell_id IS NOT NULL AND run.cell_id IS DISTINCT FROM p_cell_id THEN
        RAISE EXCEPTION 'workflow run % is not in cell %', p_run_id, p_cell_id USING ERRCODE = 'LW003';
    END IF;
    RETURN run;
END
$$;

-- The terminal event of a run, in the transaction of its decision. One per run: a run
-- reaches one terminal, and the key carries the transition.
CREATE FUNCTION workflow_run_event(run public.workflow_runs, p_transition TEXT)
RETURNS VOID
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    env public.delivery_environments;
BEGIN
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = run.environment_uid;
    INSERT INTO public.platform_events (idempotency_key, source, event_type, tenant_id, payload)
    VALUES ('run/' || run.run_id::text || '/' || p_transition, 'loop-runtime-api', 'run.' || p_transition,
        run.tenant_id, jsonb_build_object(
            'run_id', run.run_id, 'workflow_id', run.workflow_id, 'stage', run.stage, 'attempt', run.attempt,
            'component', run.component, 'project', env.project_id, 'environment', env.environment,
            'state', run.state, 'reason', coalesce(run.failure_reason, '')));
END
$$;

-- Refuses a request that does not run in READ COMMITTED (LW006).
CREATE FUNCTION workflow_request_isolation_check()
RETURNS VOID
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION 'workflow requests run in READ COMMITTED, not in %', current_setting('transaction_isolation')
            USING ERRCODE = 'LW006';
    END IF;
END
$$;

-- Counts the workflows of the tenant that hold capacity, other than p_workflow_id (the
-- workflow a retry adds a run to, or NULL for a start), under the tenant's capacity lock, and
-- raises LW008 when the plan allows no more: the request opens one workflow at most, so it
-- needs the others to be fewer than the plan allows.
CREATE FUNCTION workflow_capacity_check(p_tenant_id TEXT, p_max_open INTEGER, p_workflow_id UUID)
RETURNS VOID
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    open_count INTEGER;
BEGIN
    PERFORM public.workflow_request_lock('workflow-capacity/' || p_tenant_id);
    SELECT count(DISTINCT r.workflow_id) INTO open_count FROM public.workflow_runs r
    WHERE r.tenant_id = p_tenant_id AND r.reservation_released_at IS NULL
      AND r.workflow_id IS DISTINCT FROM p_workflow_id;
    IF open_count >= p_max_open THEN
        RAISE EXCEPTION 'tenant % holds % open workflows, its plan allows %', p_tenant_id, open_count, p_max_open
            USING ERRCODE = 'LW008';
    END IF;
END
$$;

-- What an operation ID already recorded for a component in an environment: the workflow it
-- started (whose first stage is the component), or the run of the component it retried.
-- Raises LW002 when it recorded another request than (p_kind, p_digest, p_previous_run_id);
-- returns the recorded run, or NULL when the ID recorded nothing. Each statement reads its
-- own snapshot: the second one reads only retries, so a start committed between the two is
-- not taken for a retry.
CREATE FUNCTION workflow_request_recorded(p_environment_uid UUID, p_operation_id UUID, p_component TEXT,
    p_kind TEXT, p_digest TEXT, p_previous_run_id UUID)
RETURNS public.workflow_runs
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    wf public.workflows;
    run public.workflow_runs;
BEGIN
    SELECT * INTO wf FROM public.workflows w
    WHERE w.environment_uid = p_environment_uid AND w.operation_id = p_operation_id AND w.component = p_component;
    IF FOUND THEN
        IF p_kind <> 'start' OR wf.request_digest IS DISTINCT FROM p_digest THEN
            RAISE EXCEPTION 'operation % of environment % started workflow % with another request',
                p_operation_id, p_environment_uid, wf.workflow_id USING ERRCODE = 'LW002';
        END IF;
        SELECT * INTO run FROM public.workflow_runs r
        WHERE r.workflow_id = wf.workflow_id AND r.stage = 1 AND r.attempt = 1;
        RETURN run;
    END IF;
    -- Between the two reads, a shared advisory lock until the end of the transaction: nothing
    -- holds it exclusively but the test that puts a start between them
    -- (TestAStartCommittedBetweenTheTwoReadsOfARequestIsAReplay), where its request waits.
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('workflow-request-between-reads', 0));
    SELECT * INTO run FROM public.workflow_runs r
    WHERE r.environment_uid = p_environment_uid AND r.operation_id = p_operation_id AND r.component = p_component
      AND r.previous_run_id IS NOT NULL;
    IF FOUND THEN
        IF p_kind <> 'retry' OR run.request_digest IS DISTINCT FROM p_digest
           OR run.previous_run_id IS DISTINCT FROM p_previous_run_id THEN
            RAISE EXCEPTION 'operation % of environment % started run % with another request',
                p_operation_id, p_environment_uid, run.run_id USING ERRCODE = 'LW002';
        END IF;
        RETURN run;
    END IF;
    RETURN NULL;
END
$$;

-- Starts a workflow: its stages' snapshots and its first run, which holds the first stage's
-- capacity, in the caller's transaction. The caller resolved the plan's output deadline,
-- retention and concurrency, each stage's capacity and snapshot from the revision before the
-- call; a plan without a deadline or a retention never reaches it.
CREATE FUNCTION workflow_start(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_request_digest TEXT, p_revision BIGINT, p_components TEXT[], p_active_deadlines INTEGER[],
    p_cpu_millis BIGINT[], p_memory_bytes BIGINT[], p_snapshots BYTEA[], p_output_deadline_slots INTEGER,
    p_deadline_slot_ms INTEGER, p_output_retention_seconds INTEGER, p_max_open INTEGER)
RETURNS TABLE (replayed BOOLEAN, workflow_id UUID, run_id UUID)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
SET lock_timeout = '2s'
AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;
    wf public.workflows;
    prior public.workflow_runs;
    n INTEGER;
    new_run UUID;
BEGIN
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id, p_request_digest, p_revision, p_components,
                 p_active_deadlines, p_cpu_millis, p_memory_bytes, p_snapshots, p_output_deadline_slots,
                 p_deadline_slot_ms, p_output_retention_seconds, p_max_open) > 0 THEN
        RAISE EXCEPTION 'workflow_start takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    PERFORM public.workflow_request_isolation_check();
    n := coalesce(cardinality(p_components), 0);
    IF n < 1 OR n > 16
       OR cardinality(p_active_deadlines) IS DISTINCT FROM n OR cardinality(p_snapshots) IS DISTINCT FROM n
       OR cardinality(p_cpu_millis) IS DISTINCT FROM n OR cardinality(p_memory_bytes) IS DISTINCT FROM n
       OR array_position(p_components, NULL) IS NOT NULL OR array_position(p_snapshots, NULL) IS NOT NULL
       OR array_position(p_active_deadlines, NULL) IS NOT NULL OR array_position(p_cpu_millis, NULL) IS NOT NULL
       OR array_position(p_memory_bytes, NULL) IS NOT NULL THEN
        RAISE EXCEPTION 'a workflow has 1 to 16 stages, each with a component, a deadline, a capacity and a snapshot'
            USING ERRCODE = 'LW006';
    END IF;
    IF p_output_deadline_slots <= 0 OR p_deadline_slot_ms NOT BETWEEN 1000 AND 3600000
       OR p_output_retention_seconds <= 0 OR p_max_open < 0 THEN
        RAISE EXCEPTION 'a workflow needs a positive output deadline and retention' USING ERRCODE = 'LW006';
    END IF;

    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = p_environment_uid AND e.deleted_at IS NULL
    FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not live in tenant %', p_environment_uid, p_tenant_id
            USING ERRCODE = 'LW001';
    END IF;

    prior := public.workflow_request_recorded(p_environment_uid, p_operation_id, p_components[1], 'start',
        p_request_digest, NULL);
    IF prior.run_id IS NOT NULL THEN
        RETURN QUERY SELECT true, prior.workflow_id, prior.run_id;
        RETURN;
    END IF;
    PERFORM public.workflow_request_lock('workflow-request/' || p_environment_uid::text || '/' || p_operation_id::text
        || '/' || p_components[1]);
    -- ReplayRecheck: a concurrent request with the same identity may have inserted between
    -- the first read and the lock.
    prior := public.workflow_request_recorded(p_environment_uid, p_operation_id, p_components[1], 'start',
        p_request_digest, NULL);
    IF prior.run_id IS NOT NULL THEN
        RETURN QUERY SELECT true, prior.workflow_id, prior.run_id;
        RETURN;
    END IF;
    -- A replay answers what was recorded; a new run waits for the environment to serve again.
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no run starts until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;
    PERFORM public.workflow_capacity_check(p_tenant_id, p_max_open, NULL);

    INSERT INTO public.workflows (tenant_id, environment_uid, operation_id, component, request_digest, revision,
        cell_id, placement_epoch, stage_count, output_deadline_slots, deadline_slot_ms, output_retention_seconds)
    VALUES (p_tenant_id, p_environment_uid, p_operation_id, p_components[1], p_request_digest, p_revision, env.cell_id,
        env.placement_epoch, n, p_output_deadline_slots, p_deadline_slot_ms, p_output_retention_seconds)
    RETURNING * INTO wf;

    INSERT INTO public.workflow_stages (workflow_id, stage, tenant_id, component, active_deadline_seconds,
        cpu_millis, memory_bytes, snapshot, snapshot_digest)
    SELECT wf.workflow_id, s.i, p_tenant_id, p_components[s.i], p_active_deadlines[s.i], p_cpu_millis[s.i],
        p_memory_bytes[s.i], p_snapshots[s.i], encode(sha256(p_snapshots[s.i]), 'hex')
    FROM generate_series(1, n) AS s(i);

    INSERT INTO public.workflow_runs (tenant_id, workflow_id, stage, attempt, environment_uid, component,
        operation_id, request_digest, cell_id, placement_epoch, reserved_cpu_millis, reserved_memory_bytes)
    VALUES (p_tenant_id, wf.workflow_id, 1, 1, p_environment_uid, p_components[1], p_operation_id,
        p_request_digest, env.cell_id, env.placement_epoch, p_cpu_millis[1], p_memory_bytes[1])
    RETURNING workflow_runs.run_id INTO new_run;

    RETURN QUERY SELECT false, wf.workflow_id, new_run;
END
$$;

-- A new attempt of a stage that ended without success: a new run that never reuses the
-- previous run's Job and holds the stage's capacity again. The previous attempt must be the
-- newest of its stage, have ended as Failed or Cancelled (RetryAfterTerminal) and given its
-- capacity back, which needs the cell's report of it stopped with nothing running
-- (RetryAfterRelease), so two attempts never run at once (LW007). The new attempt runs in
-- the previous one's placement, and is refused once the environment's placement moved,
-- compared by cell and epoch (PlacementEpoch, LW010).
CREATE FUNCTION workflow_retry(p_tenant_id TEXT, p_previous_run_id UUID, p_operation_id UUID,
    p_request_digest TEXT, p_max_open INTEGER)
RETURNS TABLE (replayed BOOLEAN, workflow_id UUID, run_id UUID)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
SET lock_timeout = '2s'
AS $$
#variable_conflict use_column
DECLARE
    prev public.workflow_runs;
    prior public.workflow_runs;
    stg public.workflow_stages;
    env public.delivery_environments;
    new_run UUID;
BEGIN
    IF num_nulls(p_tenant_id, p_previous_run_id, p_operation_id, p_request_digest, p_max_open) > 0 THEN
        RAISE EXCEPTION 'workflow_retry takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    PERFORM public.workflow_request_isolation_check();
    IF p_max_open < 0 OR p_request_digest !~ '^[0-9a-f]{64}$' THEN
        RAISE EXCEPTION 'workflow_retry takes a hex digest and no negative limit' USING ERRCODE = 'LW006';
    END IF;
    SELECT * INTO prev FROM public.workflow_runs r WHERE r.run_id = p_previous_run_id;
    IF NOT FOUND OR prev.tenant_id IS DISTINCT FROM p_tenant_id THEN
        RAISE EXCEPTION 'workflow run % is not in scope', p_previous_run_id USING ERRCODE = 'LW003';
    END IF;

    prior := public.workflow_request_recorded(prev.environment_uid, p_operation_id, prev.component, 'retry',
        p_request_digest, prev.run_id);
    IF prior.run_id IS NOT NULL THEN
        RETURN QUERY SELECT true, prior.workflow_id, prior.run_id;
        RETURN;
    END IF;
    -- The row locks come before the lock of the request's identity, so a request never holds
    -- its identity while it waits on a row; the function's lock_timeout bounds each wait.
    -- FOR SHARE, not FOR KEY SHARE: a move of the placement updates the row, and the retry
    -- waits for it to commit and reads the placement it left. The environment comes first, as
    -- in the delivery functions that lock it and then cancel the runs in it.
    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = prev.environment_uid AND e.deleted_at IS NULL
    FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not live in tenant %', prev.environment_uid, p_tenant_id
            USING ERRCODE = 'LW001';
    END IF;
    prev := public.workflow_run_lock(p_previous_run_id, NULL);
    PERFORM public.workflow_request_lock('workflow-request/' || prev.environment_uid::text || '/'
        || p_operation_id::text || '/' || prev.component);
    -- ReplayRecheck: a concurrent request with the same identity may have inserted between
    -- the first read and the lock.
    prior := public.workflow_request_recorded(prev.environment_uid, p_operation_id, prev.component, 'retry',
        p_request_digest, prev.run_id);
    IF prior.run_id IS NOT NULL THEN
        RETURN QUERY SELECT true, prior.workflow_id, prior.run_id;
        RETURN;
    END IF;

    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no run is retried until recovery ends', prev.environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;
    IF prev.state NOT IN ('Failed', 'Cancelled') OR prev.reservation_released_at IS NULL
       OR EXISTS (SELECT 1 FROM public.workflow_runs r
                  WHERE r.workflow_id = prev.workflow_id AND r.stage = prev.stage AND r.attempt > prev.attempt) THEN
        RAISE EXCEPTION 'run % is %, still holds its capacity, or was retried already', prev.run_id, prev.state
            USING ERRCODE = 'LW007';
    END IF;
    IF (env.cell_id, env.placement_epoch) IS DISTINCT FROM (prev.cell_id, prev.placement_epoch) THEN
        RAISE EXCEPTION 'environment % moved from cell % epoch % to cell % epoch % since run %',
            prev.environment_uid, prev.cell_id, prev.placement_epoch, env.cell_id, env.placement_epoch, prev.run_id
            USING ERRCODE = 'LW010';
    END IF;
    -- A later stage's retry adds a run to a workflow that may still hold capacity through an
    -- earlier stage; it does not open another one.
    PERFORM public.workflow_capacity_check(p_tenant_id, p_max_open, prev.workflow_id);

    SELECT * INTO stg FROM public.workflow_stages s WHERE s.workflow_id = prev.workflow_id AND s.stage = prev.stage;
    INSERT INTO public.workflow_runs (tenant_id, workflow_id, stage, attempt, previous_run_id, input_output_id,
        environment_uid, component, operation_id, request_digest, cell_id, placement_epoch,
        reserved_cpu_millis, reserved_memory_bytes)
    VALUES (p_tenant_id, prev.workflow_id, prev.stage, prev.attempt + 1, prev.run_id, prev.input_output_id,
        prev.environment_uid, prev.component, p_operation_id, p_request_digest, prev.cell_id, prev.placement_epoch,
        stg.cpu_millis, stg.memory_bytes)
    RETURNING workflow_runs.run_id INTO new_run;

    RETURN QUERY SELECT false, prev.workflow_id, new_run;
END
$$;

-- Cancels a run that has not reached a terminal: it becomes Cancelling, which blocks success,
-- failure, upload grants and a next stage, and the cell is told to stop it. It becomes
-- Cancelled only when the cell reports the stop with nothing at the run's name and the
-- outcome of every admitted pod. Asking again, or asking after a terminal, changes nothing
-- and returns the run as it is. The request role cancels in the tenant's scope; the worker
-- role cancels for the platform's own operations (an environment's deletion).
CREATE FUNCTION workflow_run_cancel(p_tenant_id TEXT, p_run_id UUID)
RETURNS public.workflow_runs
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    run public.workflow_runs;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_cancel');
    IF num_nulls(p_tenant_id, p_run_id) > 0 THEN
        RAISE EXCEPTION 'workflow_run_cancel takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, NULL);
    IF run.tenant_id IS DISTINCT FROM p_tenant_id THEN
        RAISE EXCEPTION 'workflow run % is not in scope', p_run_id USING ERRCODE = 'LW003';
    END IF;
    IF run.state IN ('Pending', 'Running', 'AwaitingOutput', 'Unknown') THEN
        UPDATE public.workflow_runs r
        SET state = 'Cancelling', unknown_reason = NULL, cell_generation = 2,
            cancel_requested_at = clock_timestamp(), updated_at = clock_timestamp()
        WHERE r.run_id = p_run_id;
    END IF;
    -- A run the cell already reported stopped ends at once: no report may come to decide it.
    RETURN public.workflow_run_decide(p_run_id);
END
$$;

REVOKE ALL ON FUNCTION workflow_request_lock(TEXT), workflow_run_lock(UUID, TEXT),
    workflow_run_event(public.workflow_runs, TEXT), workflow_capacity_check(TEXT, INTEGER, UUID),
    workflow_request_isolation_check(),
    workflow_request_recorded(UUID, UUID, TEXT, TEXT, TEXT, UUID),
    workflow_start(TEXT, UUID, UUID, TEXT, BIGINT, TEXT[], INTEGER[], BIGINT[], BIGINT[], BYTEA[], INTEGER,
        INTEGER, INTEGER, INTEGER),
    workflow_retry(TEXT, UUID, UUID, TEXT, INTEGER),
    workflow_run_cancel(TEXT, UUID)
    FROM PUBLIC;

COMMIT;
