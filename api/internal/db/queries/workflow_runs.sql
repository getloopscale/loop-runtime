-- queries/workflow_runs.sql: single executions of agentic workflows (migration 000102,
-- phase 6.1 of #1062). Every write is a call to one of the migration's functions, which
-- hold the rules of each transition; the serving roles may only read the tables. A write
-- returns the run's ID, and the store reads the run back.

-- name: StartWorkflow :one
-- Raises LW001, LW002, LW006 or LW008.
SELECT r.replayed::boolean AS replayed, r.workflow_id::text AS workflow_id, r.run_id::text AS run_id
FROM workflow_start(@tenant_id::text, @environment_uid::uuid, @operation_id::uuid, @request_digest::text,
    @revision::bigint, @components::text[], @active_deadlines::integer[], @snapshots::bytea[],
    sqlc.arg(output_deadline_seconds)::integer, sqlc.arg(output_retention_seconds)::integer,
    sqlc.arg(cpu_millis)::bigint, sqlc.arg(memory_bytes)::bigint, sqlc.arg(max_open)::integer)
    AS r(replayed, workflow_id, run_id);

-- name: RetryWorkflowRun :one
-- Raises LW001, LW002, LW003, LW006, LW007 or LW008.
SELECT r.replayed::boolean AS replayed, r.workflow_id::text AS workflow_id, r.run_id::text AS run_id
FROM workflow_retry(@tenant_id::text, @previous_run_id::uuid, @operation_id::uuid, @request_digest::text,
    sqlc.arg(cpu_millis)::bigint, sqlc.arg(memory_bytes)::bigint, sqlc.arg(max_open)::integer)
    AS r(replayed, workflow_id, run_id);

-- name: CancelWorkflowRun :one
-- Raises LW003.
SELECT r.run_id::text AS run_id FROM workflow_run_cancel(@tenant_id::text, @run_id::uuid) AS r;

-- name: ResolveWorkflowRun :one
-- Raises LW003 or LW005.
SELECT r.run_id::text AS run_id FROM workflow_run_resolve(@tenant_id::text, @run_id::uuid) AS r;

-- name: GetWorkflowRun :one
SELECT run_id::text AS run_id, tenant_id, workflow_id::text AS workflow_id, stage, attempt,
    coalesce(previous_run_id::text, '')::text AS previous_run_id,
    coalesce(input_output_id::text, '')::text AS input_output_id,
    environment_uid::text AS environment_uid, component, cell_id, placement_epoch, state,
    coalesce(unknown_reason, '')::text AS unknown_reason, coalesce(failure_reason, '')::text AS failure_reason,
    cell_generation::integer AS cell_generation, cell_acked_generation::integer AS cell_acked_generation,
    coalesce(workflow_run_uid, '')::text AS workflow_run_uid, coalesce(job_uid, '')::text AS job_uid,
    job_condition, job_absent, (stopped_absent_at IS NOT NULL)::boolean AS stopped_absent,
    coalesce(winner_output_id::text, '')::text AS winner_output_id
FROM workflow_runs
WHERE tenant_id = @tenant_id AND run_id = @run_id::uuid;

-- tenantpredicate:exempt
-- name: GetWorkflowRunAcrossTenants :one
-- Worker pool, across tenants: the run a cell's report or the results service named.
SELECT run_id::text AS run_id, tenant_id, workflow_id::text AS workflow_id, stage, attempt,
    coalesce(previous_run_id::text, '')::text AS previous_run_id,
    coalesce(input_output_id::text, '')::text AS input_output_id,
    environment_uid::text AS environment_uid, component, cell_id, placement_epoch, state,
    coalesce(unknown_reason, '')::text AS unknown_reason, coalesce(failure_reason, '')::text AS failure_reason,
    cell_generation::integer AS cell_generation, cell_acked_generation::integer AS cell_acked_generation,
    coalesce(workflow_run_uid, '')::text AS workflow_run_uid, coalesce(job_uid, '')::text AS job_uid,
    job_condition, job_absent, (stopped_absent_at IS NOT NULL)::boolean AS stopped_absent,
    coalesce(winner_output_id::text, '')::text AS winner_output_id
FROM workflow_runs
WHERE run_id = @run_id::uuid;

-- tenantpredicate:exempt
-- name: WorkflowRunsDueInCell :many
-- Worker pool, across tenants: the runs whose generation the cell's agent has not
-- acknowledged yet, oldest first.
SELECT run_id::text AS run_id FROM workflow_runs
WHERE cell_id = @cell_id AND cell_acked_generation < cell_generation
ORDER BY created_at, run_id
LIMIT sqlc.arg(batch)::integer;

-- tenantpredicate:exempt
-- name: AckWorkflowRunInCell :one
-- Raises LW003, LW004 or LW006.
SELECT r.run_id::text AS run_id
FROM workflow_run_cell_ack(@cell_id::text, @run_id::uuid, sqlc.arg(generation)::smallint, @workflow_run_uid::text) AS r;

-- tenantpredicate:exempt
-- name: ReportWorkflowRunInCell :one
-- Raises LW003, LW004 or LW006.
SELECT r.run_id::text AS run_id
FROM workflow_run_cell_report(@cell_id::text, @run_id::uuid, @workflow_run_uid::text,
    sqlc.narg(job_uid)::text, @job_condition::text, sqlc.arg(job_absent)::boolean, @pod_uids::text[],
    @pod_outcomes::text[], sqlc.arg(stopped_absent)::boolean) AS r;

-- tenantpredicate:exempt
-- name: GrantWorkflowRunUpload :one
-- Raises LW003.
SELECT workflow_run_grant_upload(@run_id::uuid, @job_uid::text, @pod_uid::text)::boolean AS granted;

-- tenantpredicate:exempt
-- name: RecordWorkflowRunOutput :one
-- Raises LW003 or LW004.
SELECT workflow_run_record_output(@run_id::uuid, @job_uid::text, @pod_uid::text, @object_key::text,
    @object_version::text, sqlc.arg(size_bytes)::bigint, @digest::text, sqlc.arg(declared_size)::bigint,
    @declared_digest::text)::text AS output_id;

-- tenantpredicate:exempt
-- name: TickWorkflowRunOutputDeadline :one
-- Raises LW003.
SELECT r.run_id::text AS run_id
FROM workflow_run_tick_output_deadline(@run_id::uuid, sqlc.arg(max_step_ms)::bigint) AS r;

-- tenantpredicate:exempt
-- name: WorkflowRunsAwaitingOutput :many
-- Worker pool, across tenants: the runs whose output deadline the loop counts.
SELECT run_id::text AS run_id FROM workflow_runs
WHERE state = 'AwaitingOutput'
ORDER BY run_id
LIMIT sqlc.arg(batch)::integer;
