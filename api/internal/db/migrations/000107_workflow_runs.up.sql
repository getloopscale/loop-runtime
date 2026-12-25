-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Single executions of agentic workflows (phase 6.1 of #1062, #1301): the tables. The
-- protocol is formal/runs: WorkflowRun.tla (the run, the cell, the pods and the outputs),
-- RunDeadline.tla (how the output deadline counts time) and RunCommands.tla (requests,
-- placement and the commands to the cell). Migrations 000108 to 000111 hold the functions
-- that write these tables; the serving roles reach them only through those functions. The
-- comment on each check names the guard of the model it holds.
--
-- A `run` component of a release is an executable definition; its presence in a delivery
-- revision starts nothing. A workflow is started by an explicit request that names the
-- revision whose definitions it runs and the ordered components of its stages, and gets the
-- executable snapshot of each stage at that moment. A run has a lifecycle of its own:
-- nothing here reads or writes the ACTIVE pointer, the delivery commands or the delivery
-- inventory, and no delivery operation starts, repeats or ends a run.
--
-- workflows                    one per request: the revision, the placement it runs in, the
--                              output deadline and the retention of outputs.
-- workflow_stages              the executable snapshot of each stage, immutable.
-- workflow_runs                one per attempt of a stage: its state, the facts the cell
--                              reported, the deadline's count, the winner and the capacity
--                              it holds.
-- workflow_run_pods            the pods the start gate admitted, and how each one ended.
-- workflow_run_intents         the upload intents the results service recorded before it
--                              handed out an authorization.
-- workflow_run_outputs         what the results service read back from the store, in the
--                              order it recorded it.
-- workflow_run_report_arrivals the cell's reports of a run awaiting its output, by the slot
--                              of the database's clock in which each arrived.
-- workflow_run_reports_used    the reports a counted slot of the deadline already used.
-- workflow_results_probes      the completed probes of the results service.
--
-- What the cell reports are facts about identities that are never reused: the UID of the
-- WorkflowRun resource, of the Job, of a pod. A fact never turns false, so a late or
-- repeated report changes nothing, and a report that contradicts a recorded fact is an
-- integrity error.
--
-- Threat model, as in 000092: the schema's owner is trusted, and the serving roles reach
-- these tables only through the functions granted to them, which hold the rules of each
-- transition. The triggers are a second net under the functions.

BEGIN;

CREATE TABLE workflows (
    workflow_id              UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id                TEXT        NOT NULL,
    environment_uid          UUID        NOT NULL,
    operation_id             UUID        NOT NULL CHECK (operation_id <> '00000000-0000-0000-0000-000000000000'),
-- The first stage's component: with the environment and the operation ID, the identity of
-- the start request.
    component                TEXT        NOT NULL CHECK (component ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'),
    request_digest           TEXT        NOT NULL CHECK (request_digest ~ '^[0-9a-f]{64}$'),
    revision                 BIGINT      NOT NULL,
-- The placement the workflow runs in, copied at the start. A retry is refused once the
-- environment's placement moved, even back to the same cell (PlacementEpoch).
    cell_id                  TEXT        NOT NULL REFERENCES cells(cell_id) ON DELETE RESTRICT,
    placement_epoch          BIGINT      NOT NULL CHECK (placement_epoch >= 1),
    stage_count              INTEGER     NOT NULL CHECK (stage_count BETWEEN 1 AND 16),
-- The output deadline, in counted slots of deadline_slot_ms each, and the retention of
-- outputs, copied at the start so a later plan change does not move them.
    output_deadline_slots    INTEGER     NOT NULL CHECK (output_deadline_slots > 0),
    deadline_slot_ms         INTEGER     NOT NULL CHECK (deadline_slot_ms BETWEEN 1000 AND 3600000),
    output_retention_seconds INTEGER     NOT NULL CHECK (output_retention_seconds > 0),
    created_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT workflows_environment
        FOREIGN KEY (environment_uid, tenant_id)
        REFERENCES delivery_environments (environment_uid, tenant_id) ON DELETE RESTRICT,
    CONSTRAINT workflows_revision
        FOREIGN KEY (environment_uid, revision)
        REFERENCES delivery_revisions (environment_uid, revision) ON DELETE RESTRICT,
    CONSTRAINT workflows_operation UNIQUE (environment_uid, operation_id, component),
    CONSTRAINT workflows_id_tenant UNIQUE (workflow_id, tenant_id)
);

CREATE TABLE workflow_stages (
    workflow_id             UUID        NOT NULL,
    stage                   INTEGER     NOT NULL CHECK (stage >= 1),
    tenant_id               TEXT        NOT NULL,
    component               TEXT        NOT NULL CHECK (component ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'),
    active_deadline_seconds INTEGER     NOT NULL CHECK (active_deadline_seconds > 0),
-- The capacity a run of the stage holds until its cell reported it stopped.
    cpu_millis              BIGINT      NOT NULL CHECK (cpu_millis >= 0),
    memory_bytes            BIGINT      NOT NULL CHECK (memory_bytes >= 0),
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
-- The request that started the run; the first run of a later stage has none.
    operation_id            UUID        CHECK (operation_id <> '00000000-0000-0000-0000-000000000000'),
    request_digest          TEXT        CHECK (request_digest ~ '^[0-9a-f]{64}$'),
    cell_id                 TEXT        NOT NULL REFERENCES cells(cell_id) ON DELETE RESTRICT,
    placement_epoch         BIGINT      NOT NULL CHECK (placement_epoch >= 1),
    state                   TEXT        NOT NULL DEFAULT 'Pending' CHECK (state IN (
        'Pending', 'Running', 'AwaitingOutput', 'Cancelling', 'Unknown', 'Succeeded', 'Failed', 'Cancelled')),
-- JobLost: the bound Job is gone with no terminal condition read. RunLost: the WorkflowRun
-- is gone before the run completed. EvidenceLost: the deadline ran out, and a producer that
-- held an upload intent was fenced before its outcome was reported.
    unknown_reason          TEXT        CHECK (unknown_reason IN ('JobLost', 'RunLost', 'EvidenceLost')),
    failure_reason          TEXT        CHECK (failure_reason IN ('JobFailed', 'OutputDeadline', 'Resolved')),
-- The commands of the run (RunCommands.tla): 1 asks the cell for the WorkflowRun, 2 asks it
-- to stop the run. The agent acknowledges the generation it wrote, and every report names
-- the generation the agent had applied when it observed the run. reported_generation is the
-- newest generation of an accepted report: an older one is ignored (StaleIgnored).
    cell_generation         SMALLINT    NOT NULL DEFAULT 1 CHECK (cell_generation IN (1, 2)),
    cell_acked_generation   SMALLINT    NOT NULL DEFAULT 0 CHECK (cell_acked_generation BETWEEN 0 AND cell_generation),
    reported_generation     SMALLINT    NOT NULL DEFAULT 0 CHECK (reported_generation BETWEEN 0 AND cell_acked_generation),
    workflow_run_uid        TEXT        CHECK (octet_length(workflow_run_uid) BETWEEN 1 AND 128),
-- Facts of the cell. The Job UID is bound once. job_gone: a report made after the
-- WorkflowRun persisted the bound Job, or after the WorkflowRun was deleted, saw no bound Job
-- at the run's name (a report made before the adoption says nothing of the bound Job).
-- run_gone: the WorkflowRun is gone. condition_lost: the bound Job is gone and no
-- WorkflowRun status holds its terminal condition, so it can no longer be read. name_empty:
-- the latest report made after the stop saw no Job at the run's name; a create still in
-- flight may put one there after it, so a later report may turn it back.
    job_uid                 TEXT        CHECK (octet_length(job_uid) BETWEEN 1 AND 128),
    job_condition           TEXT        NOT NULL DEFAULT 'none' CHECK (job_condition IN ('none', 'complete', 'failed')),
    job_gone                BOOLEAN     NOT NULL DEFAULT false,
    run_gone                BOOLEAN     NOT NULL DEFAULT false,
    condition_lost          BOOLEAN     NOT NULL DEFAULT false,
    name_empty              BOOLEAN     NOT NULL DEFAULT false,
-- The output deadline (RunDeadline.tla), in slots of the workflow's deadline_slot_ms on the
-- database's clock. It starts in the slot the run became AwaitingOutput; the evaluation of a
-- slot counts it when the slot and the one before it had a fresh report of the cell and a
-- probe of the results service.
    deadline_started_slot   BIGINT,
    deadline_evaluated_slot BIGINT,
    deadline_prev_pair      BOOLEAN     NOT NULL DEFAULT false,
    deadline_credit         INTEGER     NOT NULL DEFAULT 0 CHECK (deadline_credit >= 0),
    deadline_expired        BOOLEAN     NOT NULL DEFAULT false,
    winner_output_id        UUID,
    reserved_cpu_millis     BIGINT      NOT NULL CHECK (reserved_cpu_millis >= 0),
    reserved_memory_bytes   BIGINT      NOT NULL CHECK (reserved_memory_bytes >= 0),
    reservation_released_at TIMESTAMPTZ,
    cancel_requested_at     TIMESTAMPTZ,
    terminal_at             TIMESTAMPTZ,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT workflow_runs_stage
        FOREIGN KEY (workflow_id, stage) REFERENCES workflow_stages (workflow_id, stage) ON DELETE RESTRICT,
    CONSTRAINT workflow_runs_workflow
        FOREIGN KEY (workflow_id, tenant_id) REFERENCES workflows (workflow_id, tenant_id) ON DELETE RESTRICT,
    CONSTRAINT workflow_runs_attempt UNIQUE (workflow_id, stage, attempt),
    CONSTRAINT workflow_runs_run_tenant UNIQUE (run_id, tenant_id),
    CONSTRAINT workflow_runs_request_pair CHECK ((operation_id IS NULL) = (request_digest IS NULL)),
    CONSTRAINT workflow_runs_first_or_retry CHECK ((attempt = 1) = (previous_run_id IS NULL)),
    CONSTRAINT workflow_runs_input CHECK ((stage = 1) = (input_output_id IS NULL)),
    CONSTRAINT workflow_runs_terminal CHECK ((state IN ('Succeeded', 'Failed', 'Cancelled')) = (terminal_at IS NOT NULL)),
    CONSTRAINT workflow_runs_unknown CHECK ((state = 'Unknown') = (unknown_reason IS NOT NULL)),
    CONSTRAINT workflow_runs_failure CHECK ((state = 'Failed') = (failure_reason IS NOT NULL)),
    CONSTRAINT workflow_runs_winner CHECK ((state = 'Succeeded') = (winner_output_id IS NOT NULL)),
    CONSTRAINT workflow_runs_bound CHECK (state NOT IN ('Running', 'AwaitingOutput', 'Succeeded') OR job_uid IS NOT NULL),
-- The stop obligation holds for a run cancelled, unknown or ended, and stays once written
-- (a run that leaves Unknown for AwaitingOutput keeps it).
    CONSTRAINT workflow_runs_stop CHECK (state NOT IN ('Cancelling', 'Unknown', 'Succeeded', 'Failed', 'Cancelled')
                                         OR cell_generation = 2),
    CONSTRAINT workflow_runs_name_empty_after_stop CHECK (NOT name_empty OR cell_acked_generation = 2),
    CONSTRAINT workflow_runs_condition_lost CHECK (NOT condition_lost OR (job_gone AND job_condition = 'none')),
    CONSTRAINT workflow_runs_deadline_started CHECK (state <> 'AwaitingOutput' OR deadline_started_slot IS NOT NULL),
    CONSTRAINT workflow_runs_deadline_slots CHECK ((deadline_started_slot IS NULL) = (deadline_evaluated_slot IS NULL)),
    CONSTRAINT workflow_runs_deadline_expired CHECK (NOT deadline_expired OR deadline_started_slot IS NOT NULL),
    CONSTRAINT workflow_runs_released_when_terminal CHECK (reservation_released_at IS NULL OR terminal_at IS NOT NULL)
);

-- A request is one run per environment, operation and component; replaying it returns it.
CREATE UNIQUE INDEX uq_workflow_runs_request ON workflow_runs (environment_uid, operation_id, component)
    WHERE operation_id IS NOT NULL;
-- One run of a workflow is open at a time, and one run of a stage succeeds.
CREATE UNIQUE INDEX uq_workflow_runs_open ON workflow_runs (workflow_id)
    WHERE state NOT IN ('Succeeded', 'Failed', 'Cancelled');
CREATE UNIQUE INDEX uq_workflow_runs_success ON workflow_runs (workflow_id, stage) WHERE state = 'Succeeded';
-- What the agent of a cell must still write.
CREATE INDEX idx_workflow_runs_cell_due ON workflow_runs (cell_id) WHERE cell_acked_generation < cell_generation;
-- The runs whose output deadline is counted.
CREATE INDEX idx_workflow_runs_awaiting ON workflow_runs (run_id) WHERE state = 'AwaitingOutput';
-- The capacity a tenant holds, counted against its plan.
CREATE INDEX idx_workflow_runs_holding ON workflow_runs (tenant_id) WHERE reservation_released_at IS NULL;

-- The pods the start gate admitted (AdmitCommit), recorded before the gate answers. A pod
-- the gate refused never ran the program and has no row. state is "admitted" until the cell
-- reports the pod's final phase, or "lost" once its node was fenced before the kubelet
-- reported one.
CREATE TABLE workflow_run_pods (
    run_id      UUID        NOT NULL,
    pod_uid     TEXT        NOT NULL CHECK (octet_length(pod_uid) BETWEEN 1 AND 128),
    tenant_id   TEXT        NOT NULL,
    job_uid     TEXT        NOT NULL CHECK (octet_length(job_uid) BETWEEN 1 AND 128),
    state       TEXT        NOT NULL DEFAULT 'admitted' CHECK (state IN ('admitted', 'succeeded', 'failed', 'lost')),
    admitted_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    ended_at    TIMESTAMPTZ,
    PRIMARY KEY (run_id, pod_uid),
    CONSTRAINT workflow_run_pods_run FOREIGN KEY (run_id, tenant_id)
        REFERENCES workflow_runs (run_id, tenant_id) ON DELETE RESTRICT,
    CONSTRAINT workflow_run_pods_ended CHECK ((state = 'admitted') = (ended_at IS NULL))
);

-- An upload intent, recorded before the authorization is handed out (Grant). It is
-- resolved once the results service recorded what the key holds (recorded), or took the
-- empty key with its own conditional create (sealed).
CREATE TABLE workflow_run_intents (
    run_id      UUID        NOT NULL,
    pod_uid     TEXT        NOT NULL,
    tenant_id   TEXT        NOT NULL,
    state       TEXT        NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'recorded', 'sealed')),
    granted_at  TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    resolved_at TIMESTAMPTZ,
    PRIMARY KEY (run_id, pod_uid),
    CONSTRAINT workflow_run_intents_pod FOREIGN KEY (run_id, pod_uid)
        REFERENCES workflow_run_pods (run_id, pod_uid) ON DELETE RESTRICT,
    CONSTRAINT workflow_run_intents_resolved CHECK ((state = 'open') = (resolved_at IS NULL))
);

CREATE TABLE workflow_run_outputs (
    output_id       UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    run_id          UUID        NOT NULL,
    pod_uid         TEXT        NOT NULL,
    tenant_id       TEXT        NOT NULL,
    job_uid         TEXT        NOT NULL CHECK (octet_length(job_uid) BETWEEN 1 AND 128),
    object_key      TEXT        NOT NULL CHECK (octet_length(object_key) BETWEEN 1 AND 1024),
    object_version  TEXT        NOT NULL CHECK (octet_length(object_version) BETWEEN 1 AND 1024),
    size_bytes      BIGINT      NOT NULL CHECK (size_bytes >= 0),
    digest          TEXT        NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$'),
    declared_size   BIGINT      NOT NULL CHECK (declared_size >= 0),
    declared_digest TEXT        NOT NULL CHECK (declared_digest ~ '^[0-9a-f]{64}$'),
-- Content that matches what the producer declared (SuccessNeedsIntact); anything else
-- never wins.
    intact          BOOLEAN     GENERATED ALWAYS AS (digest = declared_digest AND size_bytes = declared_size) STORED,
-- The order in which outputs were recorded: the first one that can win does (SuccessFirstRecorded).
    record_seq      BIGINT      GENERATED ALWAYS AS IDENTITY,
    recorded_at     TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    collected_at    TIMESTAMPTZ,
    CONSTRAINT workflow_run_outputs_attempt UNIQUE (run_id, pod_uid),
    CONSTRAINT workflow_run_outputs_key UNIQUE (object_key),
    CONSTRAINT workflow_run_outputs_intent FOREIGN KEY (run_id, pod_uid)
        REFERENCES workflow_run_intents (run_id, pod_uid) ON DELETE RESTRICT
);

ALTER TABLE workflow_runs
    ADD CONSTRAINT workflow_runs_winner_output FOREIGN KEY (winner_output_id)
        REFERENCES workflow_run_outputs (output_id) ON DELETE RESTRICT,
    ADD CONSTRAINT workflow_runs_input_output FOREIGN KEY (input_output_id)
        REFERENCES workflow_run_outputs (output_id) ON DELETE RESTRICT;

-- Every report of the cell carries an identity of its own and the slot of the agent's clock
-- it was made in. A report counts for one slot at most (ReportOnce): the evaluation of a slot
-- uses the fresh reports that arrived in it and that no earlier slot used. Rows older than
-- what a later slot can use are pruned by the evaluation.
CREATE TABLE workflow_run_report_arrivals (
    run_id       UUID   NOT NULL REFERENCES workflow_runs (run_id) ON DELETE RESTRICT,
    report_id    UUID   NOT NULL,
    stamp_slot   BIGINT NOT NULL,
    arrived_slot BIGINT NOT NULL,
    PRIMARY KEY (run_id, report_id, arrived_slot)
);

CREATE TABLE workflow_run_reports_used (
    run_id       UUID   NOT NULL REFERENCES workflow_runs (run_id) ON DELETE RESTRICT,
    report_id    UUID   NOT NULL,
    stamp_slot   BIGINT NOT NULL,
    used_in_slot BIGINT NOT NULL,
    PRIMARY KEY (run_id, report_id)
);

-- A completed probe of the results service: a read of the store and this write. The
-- deadline counts only slots in which one completed.
CREATE TABLE workflow_results_probes (
    probed_at TIMESTAMPTZ PRIMARY KEY
);

-- The second net. A run keeps its identity; its state moves only along the protocol's
-- edges and never leaves a terminal; a bound UID never changes; the facts of the cell never
-- turn back; the generations only grow; the deadline's count never goes back.
CREATE FUNCTION workflow_runs_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF (NEW.run_id, NEW.tenant_id, NEW.workflow_id, NEW.stage, NEW.attempt, NEW.previous_run_id,
        NEW.input_output_id, NEW.environment_uid, NEW.component, NEW.operation_id, NEW.request_digest,
        NEW.cell_id, NEW.placement_epoch, NEW.reserved_cpu_millis, NEW.reserved_memory_bytes)
       IS DISTINCT FROM
       (OLD.run_id, OLD.tenant_id, OLD.workflow_id, OLD.stage, OLD.attempt, OLD.previous_run_id,
        OLD.input_output_id, OLD.environment_uid, OLD.component, OLD.operation_id, OLD.request_digest,
        OLD.cell_id, OLD.placement_epoch, OLD.reserved_cpu_millis, OLD.reserved_memory_bytes) THEN
        RAISE EXCEPTION 'workflow run % keeps its identity', OLD.run_id USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.state IS DISTINCT FROM OLD.state AND NOT (OLD.state, NEW.state) IN (
        ('Pending', 'Running'), ('Pending', 'Cancelling'), ('Pending', 'Unknown'),
        ('Running', 'AwaitingOutput'), ('Running', 'Unknown'), ('Running', 'Failed'), ('Running', 'Cancelling'),
        ('AwaitingOutput', 'Succeeded'), ('AwaitingOutput', 'Failed'), ('AwaitingOutput', 'Unknown'),
        ('AwaitingOutput', 'Cancelling'),
        ('Unknown', 'AwaitingOutput'), ('Unknown', 'Succeeded'), ('Unknown', 'Failed'), ('Unknown', 'Cancelling'),
        ('Cancelling', 'Cancelled')) THEN
        RAISE EXCEPTION 'workflow run % cannot go from % to %', OLD.run_id, OLD.state, NEW.state
            USING ERRCODE = 'check_violation';
    END IF;
    IF (OLD.job_uid IS NOT NULL AND NEW.job_uid IS DISTINCT FROM OLD.job_uid)
       OR (OLD.workflow_run_uid IS NOT NULL AND NEW.workflow_run_uid IS DISTINCT FROM OLD.workflow_run_uid)
       OR (OLD.job_condition <> 'none' AND NEW.job_condition IS DISTINCT FROM OLD.job_condition)
       OR (OLD.job_gone AND NOT NEW.job_gone)
       OR (OLD.run_gone AND NOT NEW.run_gone)
       OR (OLD.condition_lost AND NOT NEW.condition_lost)
       OR (OLD.deadline_expired AND NOT NEW.deadline_expired)
       OR (OLD.winner_output_id IS NOT NULL AND NEW.winner_output_id IS DISTINCT FROM OLD.winner_output_id)
       OR (OLD.reservation_released_at IS NOT NULL
           AND NEW.reservation_released_at IS DISTINCT FROM OLD.reservation_released_at)
       OR (OLD.deadline_started_slot IS NOT NULL
           AND NEW.deadline_started_slot IS DISTINCT FROM OLD.deadline_started_slot)
       OR NEW.deadline_credit < OLD.deadline_credit
       OR NEW.deadline_evaluated_slot < OLD.deadline_evaluated_slot
       OR NEW.cell_generation < OLD.cell_generation
       OR NEW.cell_acked_generation < OLD.cell_acked_generation
       OR NEW.reported_generation < OLD.reported_generation THEN
        RAISE EXCEPTION 'workflow run % changed a fact that never turns back', OLD.run_id
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;

CREATE TRIGGER workflow_runs_guard BEFORE UPDATE ON workflow_runs
    FOR EACH ROW EXECUTE FUNCTION workflow_runs_guard();

-- A pod keeps the Job it was admitted for and ends once; an intent is resolved once; a
-- stage's snapshot and a recorded output never change, but an output may be marked
-- collected, once.
CREATE FUNCTION workflow_immutable_guard() RETURNS trigger LANGUAGE plpgsql AS $$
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

CREATE TRIGGER workflows_immutable BEFORE UPDATE OR DELETE ON workflows
    FOR EACH ROW EXECUTE FUNCTION workflow_immutable_guard();
CREATE TRIGGER workflow_stages_immutable BEFORE UPDATE OR DELETE ON workflow_stages
    FOR EACH ROW EXECUTE FUNCTION workflow_immutable_guard();
CREATE TRIGGER workflow_run_pods_immutable BEFORE UPDATE OR DELETE ON workflow_run_pods
    FOR EACH ROW EXECUTE FUNCTION workflow_immutable_guard();
CREATE TRIGGER workflow_run_intents_immutable BEFORE UPDATE OR DELETE ON workflow_run_intents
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
ALTER TABLE workflow_run_intents ENABLE ROW LEVEL SECURITY;
ALTER TABLE workflow_run_intents FORCE ROW LEVEL SECURITY;
ALTER TABLE workflow_run_outputs ENABLE ROW LEVEL SECURITY;
ALTER TABLE workflow_run_outputs FORCE ROW LEVEL SECURITY;
ALTER TABLE workflow_run_report_arrivals ENABLE ROW LEVEL SECURITY;
ALTER TABLE workflow_run_report_arrivals FORCE ROW LEVEL SECURITY;
ALTER TABLE workflow_run_reports_used ENABLE ROW LEVEL SECURITY;
ALTER TABLE workflow_run_reports_used FORCE ROW LEVEL SECURITY;
ALTER TABLE workflow_results_probes ENABLE ROW LEVEL SECURITY;
ALTER TABLE workflow_results_probes FORCE ROW LEVEL SECURITY;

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
CREATE POLICY workflow_run_intents_tenant_isolation ON workflow_run_intents
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY workflow_run_outputs_tenant_isolation ON workflow_run_outputs
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- The owner, inside the functions the worker role calls, sees every tenant, as the worker's
-- own reads do (000092). The deadline's tables and the probes are written only there.
CREATE POLICY workflows_worker_functions ON workflows TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');
CREATE POLICY workflow_stages_worker_functions ON workflow_stages TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');
CREATE POLICY workflow_runs_worker_functions ON workflow_runs TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');
CREATE POLICY workflow_run_pods_worker_functions ON workflow_run_pods TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');
CREATE POLICY workflow_run_intents_worker_functions ON workflow_run_intents TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');
CREATE POLICY workflow_run_outputs_worker_functions ON workflow_run_outputs TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');
CREATE POLICY workflow_run_report_arrivals_worker_functions ON workflow_run_report_arrivals TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');
CREATE POLICY workflow_run_reports_used_worker_functions ON workflow_run_reports_used TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');
CREATE POLICY workflow_results_probes_worker_functions ON workflow_results_probes TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');

-- The owner, inside the functions the worker role calls, writes the terminal event of a run
-- of any tenant, and nothing else: the worker session carries no tenant scope, and
-- platform_events grants the owner no cross-tenant reach of its own. A request session
-- writes it under platform_events_tenant_isolation.
CREATE POLICY platform_events_workflow_run_functions ON platform_events FOR INSERT TO CURRENT_USER
    WITH CHECK (session_user = 'loop_runtime_worker' AND idempotency_key LIKE 'run/%'
                AND event_type LIKE 'run.%');

-- Privileges. 000062 and 000063 grant the request role and loop_console every new table by
-- default, and PUBLIC may execute every new function; all of it is taken back here and in
-- each later migration of this set. The serving roles read the rows their policies show.
REVOKE ALL ON workflows, workflow_stages, workflow_runs, workflow_run_pods, workflow_run_intents,
    workflow_run_outputs, workflow_run_report_arrivals, workflow_run_reports_used, workflow_results_probes
    FROM PUBLIC;
REVOKE ALL ON FUNCTION workflow_runs_guard(), workflow_immutable_guard() FROM PUBLIC;
REVOKE ALL ON workflows, workflow_stages, workflow_runs, workflow_run_pods, workflow_run_intents,
    workflow_run_outputs, workflow_run_report_arrivals, workflow_run_reports_used, workflow_results_probes
    FROM loop_runtime_worker;
GRANT SELECT ON workflows, workflow_stages, workflow_runs, workflow_run_pods, workflow_run_intents,
    workflow_run_outputs TO loop_runtime_worker;
CREATE POLICY workflows_worker_cross_tenant ON workflows FOR SELECT TO loop_runtime_worker USING (true);
CREATE POLICY workflow_stages_worker_cross_tenant ON workflow_stages FOR SELECT TO loop_runtime_worker USING (true);
CREATE POLICY workflow_runs_worker_cross_tenant ON workflow_runs FOR SELECT TO loop_runtime_worker USING (true);
CREATE POLICY workflow_run_pods_worker_cross_tenant ON workflow_run_pods FOR SELECT TO loop_runtime_worker USING (true);
CREATE POLICY workflow_run_intents_worker_cross_tenant ON workflow_run_intents FOR SELECT TO loop_runtime_worker USING (true);
CREATE POLICY workflow_run_outputs_worker_cross_tenant ON workflow_run_outputs FOR SELECT TO loop_runtime_worker USING (true);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'REVOKE ALL ON workflows, workflow_stages, workflow_runs, workflow_run_pods, workflow_run_intents, '
             || 'workflow_run_outputs, workflow_run_report_arrivals, workflow_run_reports_used, '
             || 'workflow_results_probes FROM loop_console';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'REVOKE ALL ON workflows, workflow_stages, workflow_runs, workflow_run_pods, workflow_run_intents, '
             || 'workflow_run_outputs, workflow_run_report_arrivals, workflow_run_reports_used, '
             || 'workflow_results_probes FROM loop_runtime_api';
        EXECUTE 'GRANT SELECT ON workflows, workflow_stages, workflow_runs, workflow_run_pods, '
             || 'workflow_run_intents, workflow_run_outputs TO loop_runtime_api';
    END IF;
END
$$;

COMMIT;
