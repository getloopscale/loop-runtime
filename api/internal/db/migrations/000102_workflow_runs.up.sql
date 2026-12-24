-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Single executions of agentic workflows (phase 6.1 of #1062, #1301; the protocol is
-- formal/runs/WorkflowRun.tla).
--
-- A `run` component of a release is an executable definition; its presence in a delivery
-- revision starts nothing. A workflow is started by an explicit request: it names the
-- revision whose definitions it runs and the ordered components of its stages, and gets
-- the executable snapshot of each stage at that moment. Its first run starts with it. Each
-- later stage's run is written only by the transaction that decides the success of the
-- stage before it, and reads that stage's winning output.
--
-- A run has a lifecycle of its own: nothing here reads or writes the ACTIVE pointer, the
-- delivery commands or the delivery inventory, and no delivery operation starts, repeats
-- or ends a run.
--
-- workflows        one per request: the revision, the cell and epoch it runs in, the plan's
--                  output deadline and retention, and the capacity it holds. The capacity
--                  is held until the workflow ended and the cell reported every run of it
--                  stopped with nothing running; it never expires by age.
-- workflow_stages  the executable snapshot of each stage, immutable.
-- workflow_runs    one per attempt of a stage: its state, the Job UID bound to it, the
--                  facts the cell reported, the winning output.
-- workflow_run_pods     what each pod of a run ended as, reported by the cell.
-- workflow_run_outputs  what the results service read back from the store, per pod.
--
-- What the cell reports are facts about identities that are never reused: the UID of the
-- WorkflowRun resource, of the Job, of a pod. A fact never turns false, so a late or
-- repeated report changes nothing, and a report that contradicts a recorded fact is an
-- integrity error. Every decision is taken from the recorded facts, under the workflow's
-- row lock and then the run's, in one transaction with the terminal event it emits.
--
-- The cell learns what to do from each run's cell_generation: 1 creates the WorkflowRun,
-- 2 stops it (a cancellation, or the run's terminal). The agent's writes are idempotent
-- (a deterministic name, a stop that stays set), so the agent acknowledges the generation
-- it wrote instead of holding a claim.
--
-- Threat model, as in 000092: the schema's owner is trusted, and the serving roles reach
-- these tables only through the functions granted to them, which hold the rules of each
-- transition. The triggers are a second net under the functions.
--
-- The functions raise these errors:
--   LW001 the environment is not live in the caller's scope
--   LW002 the operation ID already recorded another request
--   LW003 the run is not in the caller's scope, or not in the reporting cell
--   LW004 a report contradicts a recorded fact
--   LW005 the run's state does not allow the transition
--   LW006 a NULL or invalid argument
--   LW007 the previous attempt has not ended without success, or still holds the cell
--   LW008 the tenant's plan allows no more open workflows

BEGIN;

CREATE TABLE workflows (
    workflow_id             UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id               TEXT        NOT NULL,
    environment_uid         UUID        NOT NULL,
    operation_id            UUID        NOT NULL CHECK (operation_id <> '00000000-0000-0000-0000-000000000000'),
    request_digest          TEXT        NOT NULL CHECK (request_digest ~ '^[0-9a-f]{64}$'),
    revision                BIGINT      NOT NULL,
    cell_id                 TEXT        NOT NULL REFERENCES cells(cell_id) ON DELETE RESTRICT,
    placement_epoch         BIGINT      NOT NULL CHECK (placement_epoch >= 1),
    stage_count             INTEGER     NOT NULL CHECK (stage_count BETWEEN 1 AND 16),
-- The plan's output deadline and the retention of outputs, copied at the start so a later
-- plan change does not move them.
    output_deadline_seconds INTEGER     NOT NULL CHECK (output_deadline_seconds > 0),
    output_retention_seconds INTEGER    NOT NULL CHECK (output_retention_seconds > 0),
-- open: a run of it may still run. succeeded: its last stage succeeded. ended: a stage
-- ended without success; a new attempt of that stage opens it again.
    state                   TEXT        NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'succeeded', 'ended')),
    reserved_cpu_millis     BIGINT      NOT NULL CHECK (reserved_cpu_millis >= 0),
    reserved_memory_bytes   BIGINT      NOT NULL CHECK (reserved_memory_bytes >= 0),
    reservation_released_at TIMESTAMPTZ,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT workflows_environment
        FOREIGN KEY (environment_uid, tenant_id)
        REFERENCES delivery_environments (environment_uid, tenant_id) ON DELETE RESTRICT,
    CONSTRAINT workflows_revision
        FOREIGN KEY (environment_uid, revision)
        REFERENCES delivery_revisions (environment_uid, revision) ON DELETE RESTRICT,
    CONSTRAINT workflows_operation UNIQUE (environment_uid, operation_id),
    CONSTRAINT workflows_released_when_closed CHECK (reservation_released_at IS NULL OR state <> 'open'),
    CONSTRAINT workflows_id_tenant UNIQUE (workflow_id, tenant_id)
);

-- The open workflows of a tenant are counted against its plan.
CREATE INDEX idx_workflows_holding ON workflows (tenant_id) WHERE reservation_released_at IS NULL;

CREATE TABLE workflow_stages (
    workflow_id             UUID        NOT NULL,
    stage                   INTEGER     NOT NULL CHECK (stage >= 1),
    tenant_id               TEXT        NOT NULL,
    component               TEXT        NOT NULL CHECK (component ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'),
    active_deadline_seconds INTEGER     NOT NULL CHECK (active_deadline_seconds > 0),
    snapshot                BYTEA       NOT NULL,
    snapshot_digest         TEXT        NOT NULL,
    PRIMARY KEY (workflow_id, stage),
    CONSTRAINT workflow_stages_workflow
        FOREIGN KEY (workflow_id, tenant_id) REFERENCES workflows (workflow_id, tenant_id) ON DELETE RESTRICT,
    CONSTRAINT workflow_stages_snapshot_digest CHECK (snapshot_digest = encode(sha256(snapshot), 'hex'))
);

CREATE TABLE workflow_runs (
    run_id                  UUID        PRIMARY KEY DEFAULT gen_random_uuid()
                            CHECK (run_id <> '00000000-0000-0000-0000-000000000000'),
    tenant_id               TEXT        NOT NULL,
    workflow_id             UUID        NOT NULL,
    stage                   INTEGER     NOT NULL,
    attempt                 INTEGER     NOT NULL CHECK (attempt >= 1),
-- The attempt this one retries, and the output of the previous stage it reads.
    previous_run_id         UUID        REFERENCES workflow_runs (run_id) ON DELETE RESTRICT,
    input_output_id         UUID,
    environment_uid         UUID        NOT NULL,
    component               TEXT        NOT NULL,
-- The request that started the run; a later stage's first run has none.
    operation_id            UUID        CHECK (operation_id <> '00000000-0000-0000-0000-000000000000'),
    request_digest          TEXT        CHECK (request_digest ~ '^[0-9a-f]{64}$'),
    cell_id                 TEXT        NOT NULL REFERENCES cells(cell_id) ON DELETE RESTRICT,
    placement_epoch         BIGINT      NOT NULL CHECK (placement_epoch >= 1),
    state                   TEXT        NOT NULL DEFAULT 'Pending' CHECK (state IN (
        'Pending', 'Running', 'AwaitingOutput', 'Cancelling', 'Unknown', 'Succeeded', 'Failed', 'Cancelled')),
    unknown_reason          TEXT        CHECK (unknown_reason IN ('JobLost')),
    failure_reason          TEXT        CHECK (failure_reason IN ('JobFailed', 'OutputDeadline', 'Resolved')),
-- What the cell must hold: 1 the WorkflowRun, 2 the WorkflowRun stopped. The agent
-- acknowledges what it wrote, with the UID of the WorkflowRun it read back.
    cell_generation         SMALLINT    NOT NULL DEFAULT 1 CHECK (cell_generation IN (1, 2)),
    cell_acked_generation   SMALLINT    NOT NULL DEFAULT 0 CHECK (cell_acked_generation BETWEEN 0 AND cell_generation),
    workflow_run_uid        TEXT        CHECK (octet_length(workflow_run_uid) BETWEEN 1 AND 128),
-- Facts of the cell. The Job UID is bound once. The Job's terminal condition and its
-- absence never turn back. stopped_absent_at: the cell reported the WorkflowRun stopped,
-- no released Job at the run's name and no pod of the run running.
    job_uid                 TEXT        CHECK (octet_length(job_uid) BETWEEN 1 AND 128),
    job_condition           TEXT        NOT NULL DEFAULT 'none' CHECK (job_condition IN ('none', 'complete', 'failed')),
    job_absent              BOOLEAN     NOT NULL DEFAULT false,
    stopped_absent_at       TIMESTAMPTZ,
    last_reported_at        TIMESTAMPTZ,
-- The output deadline counts from the observed completion, only over periods in which the
-- cell's reports kept arriving and the API was there to count.
    awaiting_since          TIMESTAMPTZ,
    output_wait_ms          BIGINT      NOT NULL DEFAULT 0 CHECK (output_wait_ms >= 0),
    output_wait_ticked_at   TIMESTAMPTZ,
    winner_output_id        UUID,
    cancel_requested_at     TIMESTAMPTZ,
    terminal_at             TIMESTAMPTZ,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT workflow_runs_stage
        FOREIGN KEY (workflow_id, stage) REFERENCES workflow_stages (workflow_id, stage) ON DELETE RESTRICT,
    CONSTRAINT workflow_runs_workflow
        FOREIGN KEY (workflow_id, tenant_id) REFERENCES workflows (workflow_id, tenant_id) ON DELETE RESTRICT,
    CONSTRAINT workflow_runs_attempt UNIQUE (workflow_id, stage, attempt),
    CONSTRAINT workflow_runs_request_pair CHECK ((operation_id IS NULL) = (request_digest IS NULL)),
    CONSTRAINT workflow_runs_first_or_retry CHECK ((attempt = 1) = (previous_run_id IS NULL)),
    CONSTRAINT workflow_runs_input CHECK ((stage = 1) = (input_output_id IS NULL)),
    CONSTRAINT workflow_runs_terminal CHECK ((state IN ('Succeeded', 'Failed', 'Cancelled')) = (terminal_at IS NOT NULL)),
    CONSTRAINT workflow_runs_unknown CHECK ((state = 'Unknown') = (unknown_reason IS NOT NULL)),
    CONSTRAINT workflow_runs_failure CHECK ((state = 'Failed') = (failure_reason IS NOT NULL)),
    CONSTRAINT workflow_runs_winner CHECK ((state = 'Succeeded') = (winner_output_id IS NOT NULL)),
    CONSTRAINT workflow_runs_bound CHECK (state IN ('Pending', 'Cancelling', 'Cancelled') OR job_uid IS NOT NULL),
    CONSTRAINT workflow_runs_stop CHECK ((cell_generation = 2) = (state IN ('Cancelling', 'Succeeded', 'Failed', 'Cancelled'))),
    CONSTRAINT workflow_runs_stopped_after_stop CHECK (stopped_absent_at IS NULL OR cell_acked_generation = 2),
    CONSTRAINT workflow_runs_cancelled_absent CHECK (state <> 'Cancelled' OR stopped_absent_at IS NOT NULL)
);

-- A request is one run per environment, operation and component; replaying it returns it.
CREATE UNIQUE INDEX uq_workflow_runs_request ON workflow_runs (environment_uid, operation_id, component)
    WHERE operation_id IS NOT NULL;
-- One run of a workflow runs at a time, and one run of a stage succeeds.
CREATE UNIQUE INDEX uq_workflow_runs_open ON workflow_runs (workflow_id)
    WHERE state NOT IN ('Succeeded', 'Failed', 'Cancelled');
CREATE UNIQUE INDEX uq_workflow_runs_success ON workflow_runs (workflow_id, stage) WHERE state = 'Succeeded';
-- What the agent of a cell must still write.
CREATE INDEX idx_workflow_runs_cell_due ON workflow_runs (cell_id) WHERE cell_acked_generation < cell_generation;
-- What the output deadline loop counts.
CREATE INDEX idx_workflow_runs_awaiting ON workflow_runs (run_id) WHERE state = 'AwaitingOutput';

CREATE TABLE workflow_run_pods (
    run_id      UUID        NOT NULL REFERENCES workflow_runs (run_id) ON DELETE RESTRICT,
    pod_uid     TEXT        NOT NULL CHECK (octet_length(pod_uid) BETWEEN 1 AND 128),
    tenant_id   TEXT        NOT NULL,
    job_uid     TEXT        NOT NULL CHECK (octet_length(job_uid) BETWEEN 1 AND 128),
    outcome     TEXT        NOT NULL CHECK (outcome IN ('succeeded', 'failed')),
    reported_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (run_id, pod_uid)
);

CREATE TABLE workflow_run_outputs (
    output_id       UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    run_id          UUID        NOT NULL REFERENCES workflow_runs (run_id) ON DELETE RESTRICT,
    tenant_id       TEXT        NOT NULL,
    job_uid         TEXT        NOT NULL CHECK (octet_length(job_uid) BETWEEN 1 AND 128),
    pod_uid         TEXT        NOT NULL CHECK (octet_length(pod_uid) BETWEEN 1 AND 128),
    object_key      TEXT        NOT NULL CHECK (octet_length(object_key) BETWEEN 1 AND 1024),
    object_version  TEXT        NOT NULL CHECK (octet_length(object_version) BETWEEN 1 AND 1024),
    size_bytes      BIGINT      NOT NULL CHECK (size_bytes >= 0),
    digest          TEXT        NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$'),
    declared_size   BIGINT      NOT NULL CHECK (declared_size >= 0),
    declared_digest TEXT        NOT NULL CHECK (declared_digest ~ '^[0-9a-f]{64}$'),
-- Content that matches what the producer declared; anything else never wins.
    intact          BOOLEAN     GENERATED ALWAYS AS (digest = declared_digest AND size_bytes = declared_size) STORED,
    recorded_at     TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    collected_at    TIMESTAMPTZ,
    CONSTRAINT workflow_run_outputs_attempt UNIQUE (run_id, pod_uid),
    CONSTRAINT workflow_run_outputs_key UNIQUE (object_key)
);

ALTER TABLE workflow_runs
    ADD CONSTRAINT workflow_runs_winner_output FOREIGN KEY (winner_output_id)
        REFERENCES workflow_run_outputs (output_id) ON DELETE RESTRICT,
    ADD CONSTRAINT workflow_runs_input_output FOREIGN KEY (input_output_id)
        REFERENCES workflow_run_outputs (output_id) ON DELETE RESTRICT;

-- The second net. A run keeps its identity and snapshot; its state moves only along the
-- protocol's edges and never leaves a terminal; a bound Job UID or WorkflowRun UID never
-- changes; the Job's condition and absence never turn back; the cell generation and its
-- acknowledgement only grow.
CREATE FUNCTION workflow_runs_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF (NEW.run_id, NEW.tenant_id, NEW.workflow_id, NEW.stage, NEW.attempt, NEW.previous_run_id,
        NEW.input_output_id, NEW.environment_uid, NEW.component, NEW.operation_id, NEW.request_digest,
        NEW.cell_id, NEW.placement_epoch)
       IS DISTINCT FROM
       (OLD.run_id, OLD.tenant_id, OLD.workflow_id, OLD.stage, OLD.attempt, OLD.previous_run_id,
        OLD.input_output_id, OLD.environment_uid, OLD.component, OLD.operation_id, OLD.request_digest,
        OLD.cell_id, OLD.placement_epoch) THEN
        RAISE EXCEPTION 'workflow run % keeps its identity', OLD.run_id USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.state IS DISTINCT FROM OLD.state AND NOT (OLD.state, NEW.state) IN (
        ('Pending', 'Running'), ('Pending', 'Cancelling'),
        ('Running', 'AwaitingOutput'), ('Running', 'Unknown'), ('Running', 'Failed'), ('Running', 'Cancelling'),
        ('AwaitingOutput', 'Succeeded'), ('AwaitingOutput', 'Failed'), ('AwaitingOutput', 'Cancelling'),
        ('Unknown', 'AwaitingOutput'), ('Unknown', 'Succeeded'), ('Unknown', 'Failed'), ('Unknown', 'Cancelling'),
        ('Cancelling', 'Cancelled')) THEN
        RAISE EXCEPTION 'workflow run % cannot go from % to %', OLD.run_id, OLD.state, NEW.state
            USING ERRCODE = 'check_violation';
    END IF;
    IF (OLD.job_uid IS NOT NULL AND NEW.job_uid IS DISTINCT FROM OLD.job_uid)
       OR (OLD.workflow_run_uid IS NOT NULL AND NEW.workflow_run_uid IS DISTINCT FROM OLD.workflow_run_uid)
       OR (OLD.job_condition <> 'none' AND NEW.job_condition IS DISTINCT FROM OLD.job_condition)
       OR (OLD.job_absent AND NOT NEW.job_absent)
       OR (OLD.stopped_absent_at IS NOT NULL AND NEW.stopped_absent_at IS DISTINCT FROM OLD.stopped_absent_at)
       OR (OLD.winner_output_id IS NOT NULL AND NEW.winner_output_id IS DISTINCT FROM OLD.winner_output_id)
       OR NEW.cell_generation < OLD.cell_generation
       OR NEW.cell_acked_generation < OLD.cell_acked_generation THEN
        RAISE EXCEPTION 'workflow run % changed a fact that never turns back', OLD.run_id
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;

CREATE TRIGGER workflow_runs_guard BEFORE UPDATE ON workflow_runs
    FOR EACH ROW EXECUTE FUNCTION workflow_runs_guard();

-- A stage's snapshot, a pod's outcome and a recorded output never change; an output may
-- only be marked collected, once.
CREATE FUNCTION workflow_immutable_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_TABLE_NAME = 'workflow_run_outputs' AND TG_OP = 'UPDATE'
       AND OLD.collected_at IS NULL AND NEW.collected_at IS NOT NULL
       AND (to_jsonb(NEW) - 'collected_at') = (to_jsonb(OLD) - 'collected_at') THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% rows never change', TG_TABLE_NAME USING ERRCODE = 'check_violation';
END
$$;

CREATE TRIGGER workflow_stages_immutable BEFORE UPDATE OR DELETE ON workflow_stages
    FOR EACH ROW EXECUTE FUNCTION workflow_immutable_guard();
CREATE TRIGGER workflow_run_pods_immutable BEFORE UPDATE OR DELETE ON workflow_run_pods
    FOR EACH ROW EXECUTE FUNCTION workflow_immutable_guard();
CREATE TRIGGER workflow_run_outputs_immutable BEFORE UPDATE OR DELETE ON workflow_run_outputs
    FOR EACH ROW EXECUTE FUNCTION workflow_immutable_guard();

ALTER TABLE workflows ENABLE ROW LEVEL SECURITY;
ALTER TABLE workflows FORCE ROW LEVEL SECURITY;
ALTER TABLE workflow_stages ENABLE ROW LEVEL SECURITY;
ALTER TABLE workflow_stages FORCE ROW LEVEL SECURITY;
ALTER TABLE workflow_runs ENABLE ROW LEVEL SECURITY;
ALTER TABLE workflow_runs FORCE ROW LEVEL SECURITY;
ALTER TABLE workflow_run_pods ENABLE ROW LEVEL SECURITY;
ALTER TABLE workflow_run_pods FORCE ROW LEVEL SECURITY;
ALTER TABLE workflow_run_outputs ENABLE ROW LEVEL SECURITY;
ALTER TABLE workflow_run_outputs FORCE ROW LEVEL SECURITY;

CREATE POLICY workflows_tenant_isolation ON workflows
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY workflow_stages_tenant_isolation ON workflow_stages
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY workflow_runs_tenant_isolation ON workflow_runs
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY workflow_run_pods_tenant_isolation ON workflow_run_pods
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY workflow_run_outputs_tenant_isolation ON workflow_run_outputs
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- The owner, inside the functions the worker role calls, sees every tenant, as the
-- worker's own reads do (000092).
CREATE POLICY workflows_worker_functions ON workflows TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');
CREATE POLICY workflow_stages_worker_functions ON workflow_stages TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');
CREATE POLICY workflow_runs_worker_functions ON workflow_runs TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');
CREATE POLICY workflow_run_pods_worker_functions ON workflow_run_pods TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');
CREATE POLICY workflow_run_outputs_worker_functions ON workflow_run_outputs TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');
-- The owner, inside the functions the worker role calls, writes the terminal event of a
-- run of any tenant, and nothing else: the worker session carries no tenant scope, and
-- platform_events grants the owner no cross-tenant reach of its own. A request session
-- writes it under platform_events_tenant_isolation.
CREATE POLICY platform_events_workflow_run_functions ON platform_events FOR INSERT TO CURRENT_USER
    WITH CHECK (session_user = 'loop_runtime_worker' AND idempotency_key LIKE 'run/%'
                AND event_type LIKE 'run.%');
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

-- The workflow holds its capacity until it is closed and the cell reported every run of it
-- stopped with nothing running.
CREATE FUNCTION workflow_release_if_settled(p_workflow_id UUID)
RETURNS VOID
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
    UPDATE public.workflows w
    SET reservation_released_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE w.workflow_id = p_workflow_id AND w.state <> 'open' AND w.reservation_released_at IS NULL
      AND NOT EXISTS (SELECT 1 FROM public.workflow_runs r
                      WHERE r.workflow_id = p_workflow_id AND r.stopped_absent_at IS NULL);
END
$$;

-- Decides what the recorded facts of a run allow, under the locks its caller holds (the
-- workflow's row, then the run's). Each step is conditional on the state it leaves:
--   Pending with a bound Job                      -> Running
--   Running or Unknown, Job Complete              -> AwaitingOutput (the deadline starts)
--   AwaitingOutput, an eligible output            -> Succeeded, winner, event, next stage
--   Running, AwaitingOutput or Unknown, Job Failed-> Failed
--   Running, Job gone without a terminal          -> Unknown (JobLost)
--   Cancelling, stopped with nothing running      -> Cancelled
-- An eligible output belongs to a pod the cell reported succeeded under the bound Job, with
-- content that matches what the producer declared; the first one recorded wins. Nothing
-- decides a run in Cancelling but its confirmation.
CREATE FUNCTION workflow_run_decide(p_run_id UUID)
RETURNS public.workflow_runs
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    run public.workflow_runs;
    wf public.workflows;
    stg public.workflow_stages;
    win UUID;
BEGIN
    SELECT * INTO run FROM public.workflow_runs r WHERE r.run_id = p_run_id FOR NO KEY UPDATE;

    IF run.state = 'Pending' AND run.job_uid IS NOT NULL THEN
        UPDATE public.workflow_runs r SET state = 'Running', updated_at = clock_timestamp()
        WHERE r.run_id = p_run_id RETURNING * INTO run;
    END IF;

    IF run.state IN ('Running', 'Unknown') AND run.job_condition = 'complete' THEN
        UPDATE public.workflow_runs r
        SET state = 'AwaitingOutput', unknown_reason = NULL, awaiting_since = clock_timestamp(),
            output_wait_ticked_at = clock_timestamp(), updated_at = clock_timestamp()
        WHERE r.run_id = p_run_id RETURNING * INTO run;
    END IF;

    IF run.state = 'AwaitingOutput' THEN
        SELECT o.output_id INTO win
        FROM public.workflow_run_outputs o
        JOIN public.workflow_run_pods p ON p.run_id = o.run_id AND p.pod_uid = o.pod_uid
        WHERE o.run_id = p_run_id AND o.intact AND o.job_uid = run.job_uid
          AND p.job_uid = run.job_uid AND p.outcome = 'succeeded'
        ORDER BY o.recorded_at, o.output_id
        LIMIT 1;
        IF win IS NOT NULL THEN
            UPDATE public.workflow_runs r
            SET state = 'Succeeded', winner_output_id = win, cell_generation = 2,
                terminal_at = clock_timestamp(), updated_at = clock_timestamp()
            WHERE r.run_id = p_run_id RETURNING * INTO run;
            PERFORM public.workflow_run_event(run, 'succeeded');
            SELECT * INTO wf FROM public.workflows w WHERE w.workflow_id = run.workflow_id;
            IF run.stage < wf.stage_count THEN
                SELECT * INTO stg FROM public.workflow_stages s
                WHERE s.workflow_id = run.workflow_id AND s.stage = run.stage + 1;
                INSERT INTO public.workflow_runs (tenant_id, workflow_id, stage, attempt, input_output_id,
                    environment_uid, component, cell_id, placement_epoch)
                VALUES (run.tenant_id, run.workflow_id, stg.stage, 1, win,
                    run.environment_uid, stg.component, run.cell_id, run.placement_epoch);
            ELSE
                UPDATE public.workflows w SET state = 'succeeded', updated_at = clock_timestamp()
                WHERE w.workflow_id = run.workflow_id;
            END IF;
            RETURN run;
        END IF;
    END IF;

    IF run.state IN ('Running', 'AwaitingOutput', 'Unknown') AND run.job_condition = 'failed' THEN
        UPDATE public.workflow_runs r
        SET state = 'Failed', failure_reason = 'JobFailed', unknown_reason = NULL, cell_generation = 2,
            terminal_at = clock_timestamp(), updated_at = clock_timestamp()
        WHERE r.run_id = p_run_id RETURNING * INTO run;
        PERFORM public.workflow_run_event(run, 'failed');
        UPDATE public.workflows w SET state = 'ended', updated_at = clock_timestamp()
        WHERE w.workflow_id = run.workflow_id;
        RETURN run;
    END IF;

    IF run.state = 'Running' AND run.job_absent AND run.job_condition = 'none' THEN
        UPDATE public.workflow_runs r SET state = 'Unknown', unknown_reason = 'JobLost', updated_at = clock_timestamp()
        WHERE r.run_id = p_run_id RETURNING * INTO run;
    END IF;

    IF run.state = 'Cancelling' AND run.stopped_absent_at IS NOT NULL THEN
        UPDATE public.workflow_runs r
        SET state = 'Cancelled', terminal_at = clock_timestamp(), updated_at = clock_timestamp()
        WHERE r.run_id = p_run_id RETURNING * INTO run;
        PERFORM public.workflow_run_event(run, 'cancelled');
        UPDATE public.workflows w SET state = 'ended', updated_at = clock_timestamp()
        WHERE w.workflow_id = run.workflow_id;
    END IF;

    IF run.state IN ('Succeeded', 'Failed', 'Cancelled') THEN
        PERFORM public.workflow_release_if_settled(run.workflow_id);
    END IF;
    RETURN run;
END
$$;

-- Locks the workflow of a run and then the run, the order every function takes, and
-- returns the run. Raises LW003 when the run is not visible to the caller or, for a cell,
-- is not in that cell.
CREATE FUNCTION workflow_run_lock(p_run_id UUID, p_cell_id TEXT)
RETURNS public.workflow_runs
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    wf_id UUID;
    run public.workflow_runs;
BEGIN
    SELECT r.workflow_id INTO wf_id FROM public.workflow_runs r WHERE r.run_id = p_run_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'workflow run % is not in scope', p_run_id USING ERRCODE = 'LW003';
    END IF;
    PERFORM 1 FROM public.workflows w WHERE w.workflow_id = wf_id FOR NO KEY UPDATE;
    SELECT * INTO run FROM public.workflow_runs r WHERE r.run_id = p_run_id FOR NO KEY UPDATE;
    IF p_cell_id IS NOT NULL AND run.cell_id IS DISTINCT FROM p_cell_id THEN
        RAISE EXCEPTION 'workflow run % is not in cell %', p_run_id, p_cell_id USING ERRCODE = 'LW003';
    END IF;
    RETURN run;
END
$$;

-- Starts a workflow: its stages' snapshots, its reservation and its first run, in the
-- caller's transaction. The caller resolved the plan's output deadline, retention and
-- concurrency, the capacity and each stage's snapshot from the revision before the call;
-- a plan without a deadline or a retention never reaches it. A request whose operation ID
-- already started a workflow gets it back (replayed) when its digest matches, and LW002
-- when it does not. The open workflows of the tenant are counted under the tenant's
-- advisory lock, so two starts never both take the last one.
CREATE FUNCTION workflow_start(p_tenant_id TEXT, p_environment_uid UUID, p_operation_id UUID,
    p_request_digest TEXT, p_revision BIGINT, p_components TEXT[], p_active_deadlines INTEGER[],
    p_snapshots BYTEA[], p_output_deadline_seconds INTEGER, p_output_retention_seconds INTEGER,
    p_cpu_millis BIGINT, p_memory_bytes BIGINT, p_max_open INTEGER)
RETURNS TABLE (replayed BOOLEAN, workflow_id UUID, run_id UUID)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;
    wf public.workflows;
    n INTEGER;
    open_count INTEGER;
    new_run UUID;
BEGIN
    IF num_nulls(p_tenant_id, p_environment_uid, p_operation_id, p_request_digest, p_revision, p_components,
                 p_active_deadlines, p_snapshots, p_output_deadline_seconds, p_output_retention_seconds,
                 p_cpu_millis, p_memory_bytes, p_max_open) > 0 THEN
        RAISE EXCEPTION 'workflow_start takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    n := coalesce(cardinality(p_components), 0);
    IF n < 1 OR n > 16 OR cardinality(p_active_deadlines) IS DISTINCT FROM n
       OR cardinality(p_snapshots) IS DISTINCT FROM n
       OR array_position(p_components, NULL) IS NOT NULL OR array_position(p_snapshots, NULL) IS NOT NULL
       OR array_position(p_active_deadlines, NULL) IS NOT NULL THEN
        RAISE EXCEPTION 'a workflow has 1 to 16 stages, each with a component, a deadline and a snapshot'
            USING ERRCODE = 'LW006';
    END IF;
    IF p_output_deadline_seconds <= 0 OR p_output_retention_seconds <= 0 OR p_max_open < 0
       OR p_cpu_millis < 0 OR p_memory_bytes < 0 THEN
        RAISE EXCEPTION 'a workflow needs a positive output deadline and retention' USING ERRCODE = 'LW006';
    END IF;

    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = p_environment_uid AND e.deleted_at IS NULL
    FOR KEY SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not live in tenant %', p_environment_uid, p_tenant_id
            USING ERRCODE = 'LW001';
    END IF;

    SELECT * INTO wf FROM public.workflows w
    WHERE w.environment_uid = p_environment_uid AND w.operation_id = p_operation_id;
    IF FOUND THEN
        IF wf.request_digest IS DISTINCT FROM p_request_digest THEN
            RAISE EXCEPTION 'operation % of environment % started workflow % with another request',
                p_operation_id, p_environment_uid, wf.workflow_id USING ERRCODE = 'LW002';
        END IF;
        RETURN QUERY SELECT true, wf.workflow_id, r.run_id FROM public.workflow_runs r
            WHERE r.workflow_id = wf.workflow_id AND r.stage = 1 AND r.attempt = 1;
        RETURN;
    END IF;

    PERFORM pg_advisory_xact_lock(hashtextextended('workflows/' || p_tenant_id, 0));
    SELECT count(*) INTO open_count FROM public.workflows w
    WHERE w.tenant_id = p_tenant_id AND w.reservation_released_at IS NULL;
    IF open_count >= p_max_open THEN
        RAISE EXCEPTION 'tenant % holds % open workflows, its plan allows %', p_tenant_id, open_count, p_max_open
            USING ERRCODE = 'LW008';
    END IF;

    INSERT INTO public.workflows (tenant_id, environment_uid, operation_id, request_digest, revision, cell_id,
        placement_epoch, stage_count, output_deadline_seconds, output_retention_seconds,
        reserved_cpu_millis, reserved_memory_bytes)
    VALUES (p_tenant_id, p_environment_uid, p_operation_id, p_request_digest, p_revision, env.cell_id,
        env.placement_epoch, n, p_output_deadline_seconds, p_output_retention_seconds,
        p_cpu_millis, p_memory_bytes)
    RETURNING * INTO wf;

    INSERT INTO public.workflow_stages (workflow_id, stage, tenant_id, component, active_deadline_seconds,
        snapshot, snapshot_digest)
    SELECT wf.workflow_id, s.i, p_tenant_id, p_components[s.i], p_active_deadlines[s.i], p_snapshots[s.i],
        encode(sha256(p_snapshots[s.i]), 'hex')
    FROM generate_series(1, n) AS s(i);

    INSERT INTO public.workflow_runs (tenant_id, workflow_id, stage, attempt, environment_uid, component,
        operation_id, request_digest, cell_id, placement_epoch)
    VALUES (p_tenant_id, wf.workflow_id, 1, 1, p_environment_uid, p_components[1], p_operation_id,
        p_request_digest, env.cell_id, env.placement_epoch)
    RETURNING workflow_runs.run_id INTO new_run;

    RETURN QUERY SELECT false, wf.workflow_id, new_run;
END
$$;

-- A new attempt of a stage that ended without success: a new run that never reuses the
-- previous run's Job, and the workflow holds its capacity again. The previous attempt must
-- be the newest of its stage, have ended as Failed or Cancelled, and the cell must have
-- reported it stopped with nothing running, so two attempts never run at once (LW007).
-- Replaying the request returns the same run.
CREATE FUNCTION workflow_retry(p_tenant_id TEXT, p_previous_run_id UUID, p_operation_id UUID,
    p_request_digest TEXT, p_cpu_millis BIGINT, p_memory_bytes BIGINT, p_max_open INTEGER)
RETURNS TABLE (replayed BOOLEAN, workflow_id UUID, run_id UUID)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    prev public.workflow_runs;
    same public.workflow_runs;
    wf public.workflows;
    env public.delivery_environments;
    open_count INTEGER;
    new_run UUID;
BEGIN
    IF num_nulls(p_tenant_id, p_previous_run_id, p_operation_id, p_request_digest, p_cpu_millis,
                 p_memory_bytes, p_max_open) > 0 THEN
        RAISE EXCEPTION 'workflow_retry takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    IF p_cpu_millis < 0 OR p_memory_bytes < 0 OR p_max_open < 0 THEN
        RAISE EXCEPTION 'workflow_retry takes no negative capacity or limit' USING ERRCODE = 'LW006';
    END IF;
    prev := public.workflow_run_lock(p_previous_run_id, NULL);
    IF prev.tenant_id IS DISTINCT FROM p_tenant_id THEN
        RAISE EXCEPTION 'workflow run % is not in scope', p_previous_run_id USING ERRCODE = 'LW003';
    END IF;

    SELECT * INTO same FROM public.workflow_runs r
    WHERE r.environment_uid = prev.environment_uid AND r.operation_id = p_operation_id
      AND r.component = prev.component;
    IF FOUND THEN
        IF same.request_digest IS DISTINCT FROM p_request_digest OR same.previous_run_id IS DISTINCT FROM prev.run_id THEN
            RAISE EXCEPTION 'operation % started run % with another request', p_operation_id, same.run_id
                USING ERRCODE = 'LW002';
        END IF;
        RETURN QUERY SELECT true, same.workflow_id, same.run_id;
        RETURN;
    END IF;

    SELECT * INTO env FROM public.delivery_environments e
    WHERE e.tenant_id = p_tenant_id AND e.environment_uid = prev.environment_uid AND e.deleted_at IS NULL
    FOR KEY SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is not live in tenant %', prev.environment_uid, p_tenant_id
            USING ERRCODE = 'LW001';
    END IF;
    SELECT * INTO wf FROM public.workflows w WHERE w.workflow_id = prev.workflow_id;
    IF NOT COALESCE(prev.state IN ('Failed', 'Cancelled') AND prev.stopped_absent_at IS NOT NULL
                    AND wf.reservation_released_at IS NOT NULL, false)
       OR EXISTS (SELECT 1 FROM public.workflow_runs r
                  WHERE r.workflow_id = prev.workflow_id AND r.stage = prev.stage AND r.attempt > prev.attempt) THEN
        RAISE EXCEPTION 'run % is %, or still holds the cell, or was retried already', prev.run_id, prev.state
            USING ERRCODE = 'LW007';
    END IF;

    PERFORM pg_advisory_xact_lock(hashtextextended('workflows/' || p_tenant_id, 0));
    SELECT count(*) INTO open_count FROM public.workflows w
    WHERE w.tenant_id = p_tenant_id AND w.reservation_released_at IS NULL;
    IF open_count >= p_max_open THEN
        RAISE EXCEPTION 'tenant % holds % open workflows, its plan allows %', p_tenant_id, open_count, p_max_open
            USING ERRCODE = 'LW008';
    END IF;

    UPDATE public.workflows w
    SET state = 'open', reservation_released_at = NULL, reserved_cpu_millis = p_cpu_millis,
        reserved_memory_bytes = p_memory_bytes, updated_at = clock_timestamp()
    WHERE w.workflow_id = prev.workflow_id;

    INSERT INTO public.workflow_runs (tenant_id, workflow_id, stage, attempt, previous_run_id, input_output_id,
        environment_uid, component, operation_id, request_digest, cell_id, placement_epoch)
    VALUES (p_tenant_id, prev.workflow_id, prev.stage, prev.attempt + 1, prev.run_id, prev.input_output_id,
        prev.environment_uid, prev.component, p_operation_id, p_request_digest, prev.cell_id, prev.placement_epoch)
    RETURNING workflow_runs.run_id INTO new_run;

    RETURN QUERY SELECT false, prev.workflow_id, new_run;
END
$$;

-- Cancels a run that has not reached a terminal: it becomes Cancelling, which blocks
-- success, failure, upload grants and a next stage, and the cell is told to stop it. It
-- becomes Cancelled only when the cell reports the stop with nothing running. Asking again,
-- or asking after a terminal, changes nothing and returns the run as it is.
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
        WHERE r.run_id = p_run_id RETURNING * INTO run;
    END IF;
    RETURN run;
END
$$;

-- Ends a run held as Unknown, whose Job vanished without a terminal the cell could prove,
-- as Failed. Resolving it again returns it; resolving a run in any other state raises LW005.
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
    IF run.state <> 'Unknown' THEN
        RAISE EXCEPTION 'workflow run % is %, not Unknown', p_run_id, run.state USING ERRCODE = 'LW005';
    END IF;
    UPDATE public.workflow_runs r
    SET state = 'Failed', failure_reason = 'Resolved', unknown_reason = NULL, cell_generation = 2,
        terminal_at = clock_timestamp(), updated_at = clock_timestamp()
    WHERE r.run_id = p_run_id RETURNING * INTO run;
    PERFORM public.workflow_run_event(run, 'failed');
    UPDATE public.workflows w SET state = 'ended', updated_at = clock_timestamp()
    WHERE w.workflow_id = run.workflow_id;
    RETURN run;
END
$$;

-- The agent of the cell wrote generation p_generation of the run (the WorkflowRun, or its
-- stop) and read back the WorkflowRun with UID p_workflow_run_uid. The first
-- acknowledgement binds the UID; another UID later is an integrity error (LW004). Returns
-- the run.
CREATE FUNCTION workflow_run_cell_ack(p_cell_id TEXT, p_run_id UUID, p_generation SMALLINT, p_workflow_run_uid TEXT)
RETURNS public.workflow_runs
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    run public.workflow_runs;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_cell_ack');
    IF num_nulls(p_cell_id, p_run_id, p_generation, p_workflow_run_uid) > 0 THEN
        RAISE EXCEPTION 'workflow_run_cell_ack takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    IF octet_length(p_workflow_run_uid) NOT BETWEEN 1 AND 128 THEN
        RAISE EXCEPTION 'a WorkflowRun UID is 1 to 128 bytes' USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, p_cell_id);
    IF p_generation < 1 OR p_generation > run.cell_generation THEN
        RAISE EXCEPTION 'workflow run % asks for generation %, not %', p_run_id, run.cell_generation, p_generation
            USING ERRCODE = 'LW006';
    END IF;
    IF run.workflow_run_uid IS NOT NULL AND run.workflow_run_uid <> p_workflow_run_uid THEN
        RAISE EXCEPTION 'workflow run % is bound to WorkflowRun %, not %', p_run_id, run.workflow_run_uid,
            p_workflow_run_uid USING ERRCODE = 'LW004';
    END IF;
    UPDATE public.workflow_runs r
    SET workflow_run_uid = p_workflow_run_uid,
        cell_acked_generation = greatest(r.cell_acked_generation, p_generation),
        updated_at = clock_timestamp()
    WHERE r.run_id = p_run_id RETURNING * INTO run;
    RETURN run;
END
$$;

-- The cell's report of a run, read from the bound WorkflowRun: the Job UID it persisted,
-- the Job's terminal condition, whether the Job with that UID is gone, the outcomes of its
-- pods, and whether the stopped WorkflowRun has nothing left running. Each fact is
-- recorded once; a fact that contradicts a recorded one raises LW004, and a report older
-- than a recorded fact (a condition of none, a Job not yet gone) adds nothing. Then the
-- run is decided. Returns the run.
CREATE FUNCTION workflow_run_cell_report(p_cell_id TEXT, p_run_id UUID, p_workflow_run_uid TEXT,
    p_job_uid TEXT, p_job_condition TEXT, p_job_absent BOOLEAN, p_pod_uids TEXT[], p_pod_outcomes TEXT[],
    p_stopped_absent BOOLEAN)
RETURNS public.workflow_runs
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    run public.workflow_runs;
    i INTEGER;
    prior TEXT;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_cell_report');
    IF num_nulls(p_cell_id, p_run_id, p_workflow_run_uid, p_job_condition, p_job_absent, p_pod_uids,
                 p_pod_outcomes, p_stopped_absent) > 0 THEN
        RAISE EXCEPTION 'workflow_run_cell_report takes no NULL argument but the Job UID' USING ERRCODE = 'LW006';
    END IF;
    IF p_job_condition NOT IN ('none', 'complete', 'failed')
       OR cardinality(p_pod_uids) IS DISTINCT FROM cardinality(p_pod_outcomes)
       OR array_position(p_pod_uids, NULL) IS NOT NULL OR array_position(p_pod_outcomes, NULL) IS NOT NULL
       OR (p_job_uid IS NULL AND (p_job_condition <> 'none' OR p_job_absent OR cardinality(p_pod_uids) > 0))
       OR (p_job_uid IS NOT NULL AND octet_length(p_job_uid) NOT BETWEEN 1 AND 128) THEN
        RAISE EXCEPTION 'workflow_run_cell_report: a malformed report of run %', p_run_id USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, p_cell_id);
    IF run.workflow_run_uid IS DISTINCT FROM p_workflow_run_uid THEN
        RAISE EXCEPTION 'workflow run % is bound to WorkflowRun %, the report came from %', p_run_id,
            coalesce(run.workflow_run_uid, 'none'), p_workflow_run_uid USING ERRCODE = 'LW004';
    END IF;

    -- A run in Cancelling binds no Job: what decides it is the cell's stop.
    IF p_job_uid IS NOT NULL AND run.job_uid IS NULL AND run.state <> 'Cancelling' THEN
        UPDATE public.workflow_runs r SET job_uid = p_job_uid, updated_at = clock_timestamp()
        WHERE r.run_id = p_run_id RETURNING * INTO run;
    END IF;
    IF p_job_uid IS NOT NULL AND run.job_uid IS NOT NULL THEN
        IF run.job_uid <> p_job_uid THEN
            RAISE EXCEPTION 'workflow run % is bound to Job %, the report names %', p_run_id, run.job_uid, p_job_uid
                USING ERRCODE = 'LW004';
        END IF;
        IF run.job_condition <> 'none' AND p_job_condition <> 'none' AND run.job_condition <> p_job_condition THEN
            RAISE EXCEPTION 'Job % of run % was %, the report says %', p_job_uid, p_run_id, run.job_condition,
                p_job_condition USING ERRCODE = 'LW004';
        END IF;
        UPDATE public.workflow_runs r
        SET job_condition = CASE WHEN r.job_condition = 'none' THEN p_job_condition ELSE r.job_condition END,
            job_absent = r.job_absent OR p_job_absent,
            updated_at = clock_timestamp()
        WHERE r.run_id = p_run_id RETURNING * INTO run;

        FOR i IN 1 .. coalesce(cardinality(p_pod_uids), 0) LOOP
            IF p_pod_outcomes[i] NOT IN ('succeeded', 'failed') OR octet_length(p_pod_uids[i]) NOT BETWEEN 1 AND 128 THEN
                RAISE EXCEPTION 'workflow_run_cell_report: a malformed pod of run %', p_run_id USING ERRCODE = 'LW006';
            END IF;
            SELECT p.outcome INTO prior FROM public.workflow_run_pods p
            WHERE p.run_id = p_run_id AND p.pod_uid = p_pod_uids[i];
            IF FOUND THEN
                IF prior <> p_pod_outcomes[i] THEN
                    RAISE EXCEPTION 'pod % of run % was %, the report says %', p_pod_uids[i], p_run_id, prior,
                        p_pod_outcomes[i] USING ERRCODE = 'LW004';
                END IF;
            ELSE
                INSERT INTO public.workflow_run_pods (run_id, pod_uid, tenant_id, job_uid, outcome)
                VALUES (p_run_id, p_pod_uids[i], run.tenant_id, p_job_uid, p_pod_outcomes[i]);
            END IF;
        END LOOP;
    END IF;

    IF p_stopped_absent AND run.stopped_absent_at IS NULL THEN
        IF run.cell_acked_generation < 2 THEN
            RAISE EXCEPTION 'workflow run % reported stopped before its stop was acknowledged', p_run_id
                USING ERRCODE = 'LW004';
        END IF;
        UPDATE public.workflow_runs r SET stopped_absent_at = clock_timestamp() WHERE r.run_id = p_run_id;
    END IF;
    UPDATE public.workflow_runs r SET last_reported_at = clock_timestamp() WHERE r.run_id = p_run_id;

    RETURN public.workflow_run_decide(p_run_id);
END
$$;

-- Whether the results service may give pod p_pod_uid of Job p_job_uid an upload
-- authorization for run p_run_id: the run is Running or AwaitingOutput, the Job is the one
-- bound to it, the pod was not reported failed, and nothing was recorded for the pod yet.
-- The run's row lock orders it with a cancellation: a grant never follows a committed
-- Cancelling.
CREATE FUNCTION workflow_run_grant_upload(p_run_id UUID, p_job_uid TEXT, p_pod_uid TEXT)
RETURNS BOOLEAN
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    run public.workflow_runs;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_grant_upload');
    IF num_nulls(p_run_id, p_job_uid, p_pod_uid) > 0 THEN
        RAISE EXCEPTION 'workflow_run_grant_upload takes no NULL argument' USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, NULL);
    RETURN COALESCE(run.state IN ('Running', 'AwaitingOutput') AND run.job_uid = p_job_uid
        AND NOT EXISTS (SELECT 1 FROM public.workflow_run_pods p
                        WHERE p.run_id = p_run_id AND p.pod_uid = p_pod_uid AND p.outcome = 'failed')
        AND NOT EXISTS (SELECT 1 FROM public.workflow_run_outputs o
                        WHERE o.run_id = p_run_id AND o.pod_uid = p_pod_uid), false);
END
$$;

-- The results service read back the object a producer wrote under its own key. Recording
-- the same object again returns the same output; a different object for the same pod or
-- key raises LW004. An output is recorded whatever the run's state, and wins only through
-- the decision. Returns the output's ID, and decides the run.
CREATE FUNCTION workflow_run_record_output(p_run_id UUID, p_job_uid TEXT, p_pod_uid TEXT, p_object_key TEXT,
    p_object_version TEXT, p_size_bytes BIGINT, p_digest TEXT, p_declared_size BIGINT, p_declared_digest TEXT)
RETURNS UUID
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    run public.workflow_runs;
    o public.workflow_run_outputs;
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
    INSERT INTO public.workflow_run_outputs (run_id, tenant_id, job_uid, pod_uid, object_key, object_version,
        size_bytes, digest, declared_size, declared_digest)
    VALUES (p_run_id, run.tenant_id, p_job_uid, p_pod_uid, p_object_key, p_object_version, p_size_bytes,
        p_digest, p_declared_size, p_declared_digest)
    RETURNING * INTO o;
    PERFORM public.workflow_run_decide(p_run_id);
    RETURN o.output_id;
END
$$;

-- Counts the output deadline of a run in AwaitingOutput. The time since the last count is
-- added, up to p_max_step_ms, only while the cell's last report is at most p_max_step_ms
-- old: a period without the cell's reports, or without the API to count, adds nothing.
-- Once the count reaches the plan's deadline with no eligible output recorded, the run
-- fails. An eligible output wins in the same decision first. Returns the run.
CREATE FUNCTION workflow_run_tick_output_deadline(p_run_id UUID, p_max_step_ms BIGINT)
RETURNS public.workflow_runs
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    run public.workflow_runs;
    wf public.workflows;
    now_ts TIMESTAMPTZ := clock_timestamp();
    step BIGINT;
BEGIN
    PERFORM public.delivery_worker_call_alone('workflow_run_tick_output_deadline');
    IF num_nulls(p_run_id, p_max_step_ms) > 0 OR p_max_step_ms <= 0 THEN
        RAISE EXCEPTION 'workflow_run_tick_output_deadline takes a run and a positive step' USING ERRCODE = 'LW006';
    END IF;
    run := public.workflow_run_lock(p_run_id, NULL);
    run := public.workflow_run_decide(p_run_id);
    IF run.state <> 'AwaitingOutput' THEN
        RETURN run;
    END IF;
    step := 0;
    IF run.last_reported_at IS NOT NULL AND now_ts - run.last_reported_at <= make_interval(secs => p_max_step_ms / 1000.0) THEN
        step := least(p_max_step_ms, greatest(0, (extract(epoch FROM now_ts - run.output_wait_ticked_at) * 1000)::BIGINT));
    END IF;
    UPDATE public.workflow_runs r
    SET output_wait_ms = r.output_wait_ms + step, output_wait_ticked_at = now_ts, updated_at = now_ts
    WHERE r.run_id = p_run_id RETURNING * INTO run;
    SELECT * INTO wf FROM public.workflows w WHERE w.workflow_id = run.workflow_id;
    IF run.output_wait_ms >= wf.output_deadline_seconds::BIGINT * 1000 THEN
        UPDATE public.workflow_runs r
        SET state = 'Failed', failure_reason = 'OutputDeadline', cell_generation = 2,
            terminal_at = now_ts, updated_at = now_ts
        WHERE r.run_id = p_run_id RETURNING * INTO run;
        PERFORM public.workflow_run_event(run, 'failed');
        UPDATE public.workflows w SET state = 'ended', updated_at = now_ts WHERE w.workflow_id = run.workflow_id;
    END IF;
    RETURN run;
END
$$;

-- Privileges. 000062 and 000063 grant the request role and loop_console every new table
-- by default, and PUBLIC may execute every new function; all of it is taken back. The
-- serving roles read the rows their policies show and execute the functions of their part:
-- the request role starts, retries, cancels and resolves under the tenant's scope; the
-- worker role, which serves the cells' agents and the results service across tenants,
-- acknowledges, reports, grants, records, counts the deadline, and cancels for the
-- platform's own operations (an environment's deletion).
REVOKE ALL ON workflows, workflow_stages, workflow_runs, workflow_run_pods, workflow_run_outputs FROM PUBLIC;
REVOKE ALL ON FUNCTION workflow_runs_guard(), workflow_immutable_guard(),
    workflow_run_event(public.workflow_runs, TEXT), workflow_release_if_settled(UUID),
    workflow_run_decide(UUID), workflow_run_lock(UUID, TEXT),
    workflow_start(TEXT, UUID, UUID, TEXT, BIGINT, TEXT[], INTEGER[], BYTEA[], INTEGER, INTEGER, BIGINT, BIGINT, INTEGER),
    workflow_retry(TEXT, UUID, UUID, TEXT, BIGINT, BIGINT, INTEGER),
    workflow_run_cancel(TEXT, UUID), workflow_run_resolve(TEXT, UUID),
    workflow_run_cell_ack(TEXT, UUID, SMALLINT, TEXT),
    workflow_run_cell_report(TEXT, UUID, TEXT, TEXT, TEXT, BOOLEAN, TEXT[], TEXT[], BOOLEAN),
    workflow_run_grant_upload(UUID, TEXT, TEXT),
    workflow_run_record_output(UUID, TEXT, TEXT, TEXT, TEXT, BIGINT, TEXT, BIGINT, TEXT),
    workflow_run_tick_output_deadline(UUID, BIGINT)
    FROM PUBLIC;
REVOKE ALL ON workflows, workflow_stages, workflow_runs, workflow_run_pods, workflow_run_outputs FROM loop_runtime_worker;
GRANT SELECT ON workflows, workflow_stages, workflow_runs, workflow_run_pods, workflow_run_outputs TO loop_runtime_worker;
GRANT EXECUTE ON FUNCTION workflow_run_cancel(TEXT, UUID),
    workflow_run_cell_ack(TEXT, UUID, SMALLINT, TEXT),
    workflow_run_cell_report(TEXT, UUID, TEXT, TEXT, TEXT, BOOLEAN, TEXT[], TEXT[], BOOLEAN),
    workflow_run_grant_upload(UUID, TEXT, TEXT),
    workflow_run_record_output(UUID, TEXT, TEXT, TEXT, TEXT, BIGINT, TEXT, BIGINT, TEXT),
    workflow_run_tick_output_deadline(UUID, BIGINT)
    TO loop_runtime_worker;
CREATE POLICY workflows_worker_cross_tenant ON workflows FOR SELECT TO loop_runtime_worker USING (true);
CREATE POLICY workflow_stages_worker_cross_tenant ON workflow_stages FOR SELECT TO loop_runtime_worker USING (true);
CREATE POLICY workflow_runs_worker_cross_tenant ON workflow_runs FOR SELECT TO loop_runtime_worker USING (true);
CREATE POLICY workflow_run_pods_worker_cross_tenant ON workflow_run_pods FOR SELECT TO loop_runtime_worker USING (true);
CREATE POLICY workflow_run_outputs_worker_cross_tenant ON workflow_run_outputs FOR SELECT TO loop_runtime_worker USING (true);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'REVOKE ALL ON workflows, workflow_stages, workflow_runs, workflow_run_pods, workflow_run_outputs FROM loop_console';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'REVOKE ALL ON workflows, workflow_stages, workflow_runs, workflow_run_pods, workflow_run_outputs FROM loop_runtime_api';
        EXECUTE 'GRANT SELECT ON workflows, workflow_stages, workflow_runs, workflow_run_pods, workflow_run_outputs TO loop_runtime_api';
        EXECUTE 'GRANT EXECUTE ON FUNCTION '
             || 'workflow_start(TEXT, UUID, UUID, TEXT, BIGINT, TEXT[], INTEGER[], BYTEA[], INTEGER, INTEGER, BIGINT, BIGINT, INTEGER), '
             || 'workflow_retry(TEXT, UUID, UUID, TEXT, BIGINT, BIGINT, INTEGER), '
             || 'workflow_run_cancel(TEXT, UUID), workflow_run_resolve(TEXT, UUID) TO loop_runtime_api';
    END IF;
END
$$;

COMMIT;
