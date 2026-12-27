-- queries/workflow_runs.sql: single executions of agentic workflows (migrations 000108 to
-- 000112, phase 6.1 of #1062). Every write is a call to one of the migrations' functions,
-- which hold the rules of each transition; the serving roles may only read the tables. A
-- write that returns a run returns its ID, and the store reads the run back.

-- name: StartWorkflow :one
-- Raises LW001, LW002, LW006, LW008 or LW009.
SELECT r.replayed::boolean AS replayed, r.workflow_id::text AS workflow_id, r.run_id::text AS run_id
FROM workflow_start(@tenant_id::text, @environment_uid::uuid, @operation_id::uuid, @request_digest::text,
    @revision::bigint, @components::text[], @active_deadlines::integer[], @cpu_millis::bigint[],
    @memory_bytes::bigint[], @snapshots::bytea[], sqlc.arg(output_deadline_slots)::integer,
    sqlc.arg(deadline_slot_ms)::integer, sqlc.arg(output_retention_seconds)::integer,
    sqlc.arg(max_open)::integer) AS r(replayed, workflow_id, run_id);

-- name: RetryWorkflowRun :one
-- Raises LW001, LW002, LW003, LW006, LW007, LW008, LW009 or LW010.
SELECT r.replayed::boolean AS replayed, r.workflow_id::text AS workflow_id, r.run_id::text AS run_id
FROM workflow_retry(@tenant_id::text, @previous_run_id::uuid, @operation_id::uuid, @request_digest::text,
    sqlc.arg(max_open)::integer) AS r(replayed, workflow_id, run_id);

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
    job_condition, job_gone, run_gone, condition_lost, name_empty, deadline_credit, deadline_expired,
    coalesce(winner_output_id::text, '')::text AS winner_output_id,
    (reservation_released_at IS NOT NULL)::boolean AS reservation_released
FROM workflow_runs
WHERE tenant_id = @tenant_id AND run_id = @run_id::uuid;

-- tenantpredicate:exempt
-- name: GetWorkflowRunAcrossTenants :one
-- Worker pool, across tenants: the run a cell, the start gate or the results service named.
SELECT run_id::text AS run_id, tenant_id, workflow_id::text AS workflow_id, stage, attempt,
    coalesce(previous_run_id::text, '')::text AS previous_run_id,
    coalesce(input_output_id::text, '')::text AS input_output_id,
    environment_uid::text AS environment_uid, component, cell_id, placement_epoch, state,
    coalesce(unknown_reason, '')::text AS unknown_reason, coalesce(failure_reason, '')::text AS failure_reason,
    cell_generation::integer AS cell_generation, cell_acked_generation::integer AS cell_acked_generation,
    coalesce(workflow_run_uid, '')::text AS workflow_run_uid, coalesce(job_uid, '')::text AS job_uid,
    job_condition, job_gone, run_gone, condition_lost, name_empty, deadline_credit, deadline_expired,
    coalesce(winner_output_id::text, '')::text AS winner_output_id,
    (reservation_released_at IS NOT NULL)::boolean AS reservation_released
FROM workflow_runs
WHERE run_id = @run_id::uuid;

-- name: WorkflowRunsDueInCell :many
-- Worker pool, across tenants: the runs whose generation the cell's agent has not
-- acknowledged.
SELECT d.run_id::text AS run_id, d.tenant_id::text AS tenant_id, d.workflow_id::text AS workflow_id,
    d.stage::integer AS stage, d.attempt::integer AS attempt, d.environment_uid::text AS environment_uid,
    d.component::text AS component, d.cell_generation::integer AS cell_generation,
    d.active_deadline_seconds::integer AS active_deadline_seconds, d.deadline_slot_ms::integer AS deadline_slot_ms,
    d.snapshot::bytea AS snapshot, d.snapshot_digest::text AS snapshot_digest,
    coalesce(d.input_object_key, '')::text AS input_object_key,
    coalesce(d.input_object_version, '')::text AS input_object_version,
    coalesce(d.input_digest, '')::text AS input_digest
FROM workflow_run_cell_due(@cell_id::text, @batch::integer) AS d;

-- name: AckWorkflowRunCell :one
-- Raises LW003, LW004 or LW006.
SELECT r.run_id::text AS run_id
FROM workflow_run_cell_ack(@cell_id::text, @run_id::uuid, sqlc.arg(generation)::smallint,
    sqlc.narg(workflow_run_uid)::text) AS r;

-- name: AdmitWorkflowRunPod :one
-- Raises LW003 or LW006.
SELECT workflow_run_admit(@run_id::uuid, @job_uid::text, @pod_uid::text)::boolean AS admitted;

-- name: ReportWorkflowRunCell :one
-- Raises LW003, LW004 or LW006. Returns accepted, ahead or stale.
SELECT workflow_run_cell_report(@cell_id::text, @run_id::uuid, sqlc.arg(generation)::smallint,
    @report_id::uuid, sqlc.arg(stamp_slot)::bigint, sqlc.narg(workflow_run_uid)::text,
    sqlc.narg(persisted_job_uid)::text, sqlc.narg(job_at_name)::text, @job_condition::text,
    sqlc.narg(condition_of)::text, sqlc.arg(condition_lost)::boolean, @pod_uids::text[], @pod_jobs::text[],
    @pod_outcomes::text[])::text AS outcome;

-- name: GrantWorkflowRunUpload :one
-- Raises LW003 or LW006.
SELECT workflow_run_grant_upload(@run_id::uuid, @job_uid::text, @pod_uid::text)::boolean AS granted;

-- name: RecordWorkflowRunOutput :one
-- Raises LW003, LW004, LW005 or LW006.
SELECT workflow_run_record_output(@run_id::uuid, @job_uid::text, @pod_uid::text, @object_key::text,
    @object_version::text, sqlc.arg(size_bytes)::bigint, @digest::text, sqlc.arg(declared_size)::bigint,
    @declared_digest::text)::text AS output_id;

-- name: MaySealWorkflowRunKey :one
-- Raises LW003 or LW006.
SELECT workflow_run_may_seal(@run_id::uuid, @pod_uid::text)::boolean AS allowed;

-- name: SealWorkflowRunKey :exec
-- Raises LW003, LW005 or LW006.
SELECT workflow_run_seal(@run_id::uuid, @pod_uid::text);

-- name: CollectWorkflowRunOutput :one
-- Raises LW003 or LW006.
SELECT workflow_run_collect_output(@output_id::uuid)::boolean AS collected;

-- name: ProbeWorkflowResults :exec
SELECT workflow_results_probe();

-- name: TickWorkflowRunDeadline :one
-- Raises LW003 or LW006.
SELECT r.run_id::text AS run_id FROM workflow_run_tick_deadline(@run_id::uuid) AS r;

-- tenantpredicate:exempt
-- name: WorkflowRunsAwaitingOutput :many
-- Worker pool, across tenants: the runs whose output deadline the worker counts.
SELECT run_id::text AS run_id FROM workflow_runs WHERE state = 'AwaitingOutput' ORDER BY run_id;

-- tenantpredicate:exempt
-- name: WorkflowRunsOpenInCell :many
-- Worker pool, across tenants: the runs of a cell that still hold their capacity, in run ID
-- order after @after_run_id (the nil UUID for the first page), each with the deadline slot
-- the agent stamps its reports with. A run leaves the list once its reservation is released,
-- which is final: the cell's agent ends its reconciliation of a run it does not find here.
-- The partial index idx_workflow_runs_holding bounds the scan to the runs that hold capacity.
SELECT r.run_id::text AS run_id, r.cell_generation::integer AS cell_generation,
    r.cell_acked_generation::integer AS cell_acked_generation, coalesce(r.job_uid, '')::text AS job_uid,
    w.deadline_slot_ms::integer AS deadline_slot_ms
FROM workflow_runs r
JOIN workflows w ON w.workflow_id = r.workflow_id
WHERE r.reservation_released_at IS NULL AND r.cell_id = @cell_id::text AND r.run_id > @after_run_id::uuid
ORDER BY r.run_id
LIMIT @batch::integer;
