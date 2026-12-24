// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// PostgresWorkflowRuns stores single executions of agentic workflows (migration 000102,
// phase 6.1 of #1062; formal/runs/WorkflowRun.tla). Every write is a call to one of the
// migration's functions, which hold the rules of each transition; the serving roles can
// only read the tables. Start, Retry, Cancel and Resolve run on the request role, in the
// tenant's scope, on whatever DB they are given (a transaction or a pool). Ack, Report,
// GrantUpload, RecordOutput and TickOutputDeadline run on the worker role that serves the
// cells' agents and the results service, one function per transaction.
//
// The run's lifecycle is its own: no method reads or writes the ACTIVE pointer or the
// delivery outbox.
type PostgresWorkflowRuns struct {
	DB db.DBTX
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// The errors the migration's functions raise, by SQLSTATE.
var workflowRunFunctionErrors = map[string]error{
	"LW001": ports.ErrRunEnvironmentNotFound,
	"LW002": ports.ErrRunRequestConflict,
	"LW003": ports.ErrRunNotFound,
	"LW004": ports.ErrRunIntegrity,
	"LW005": ports.ErrRunTransitionNotAllowed,
	"LW006": ports.ErrRunInvalidRequest,
	"LW007": ports.ErrRunRetryNotAllowed,
	"LW008": ports.ErrRunConcurrencyLimit,
	"LD007": ports.ErrRunWorkerCallNotAlone,
}

func workflowRunError(what string, err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if domain, ok := workflowRunFunctionErrors[pgErr.Code]; ok {
			return fmt.Errorf("workflow runs: %s: %s: %w", what, pgErr.Message, domain)
		}
		if refusesTheArgumentsForGood(pgErr.Code) {
			return fmt.Errorf("workflow runs: %s: %w: %w", what, ports.ErrRunInvalidRequest, err)
		}
	}
	return fmt.Errorf("workflow runs: %s: %w", what, err)
}

func invalidRun(format string, args ...any) error {
	return fmt.Errorf("workflow runs: "+format+": %w", append(args, ports.ErrRunInvalidRequest)...)
}

func parseRunUUID(what, s string) (pgtype.UUID, error) {
	var u pgtype.UUID
	if !canonicalUUID.MatchString(s) || s == "00000000-0000-0000-0000-000000000000" {
		return u, invalidRun("%s id %q is not a canonical, non-nil UUID", what, s)
	}
	if err := u.Scan(s); err != nil {
		return u, invalidRun("%s id %q is not a UUID: %v", what, s, err)
	}
	return u, nil
}

// wholeSeconds is d in seconds, for a duration of at least one whole second that fits a
// PostgreSQL integer.
func wholeSeconds(what string, d time.Duration) (int32, error) {
	if d < time.Second || d%time.Second != 0 || d/time.Second > 1<<31-1 {
		return 0, invalidRun("%s %s is not a positive number of whole seconds", what, d)
	}
	return int32(d / time.Second), nil
}

// identity is a UID the cell reports: 1 to 128 bytes of text PostgreSQL can hold.
func identity(what, s string) error {
	if s == "" || len(s) > 128 {
		return invalidRun("the %s %q is not 1 to 128 bytes", what, s)
	}
	if err := textTheDatabaseHolds(what, s); err != nil {
		return invalidRun("the %s %q holds a NUL character or is not UTF-8", what, s)
	}
	return nil
}

func validateCapacity(cpu, memory int64, maxOpen int) error {
	if cpu < 0 || memory < 0 {
		return invalidRun("the capacity %dm CPU, %d bytes is negative", cpu, memory)
	}
	if maxOpen < 0 || maxOpen > 1<<31-1 {
		return invalidRun("the open workflow limit %d is out of range", maxOpen)
	}
	return nil
}

// Start starts a workflow: the snapshots of its stages, the capacity it holds and its first
// run. A request whose operation ID already started a workflow gets its first run back
// (Replayed) when its digest matches, and ErrRunRequestConflict when it does not.
func (s *PostgresWorkflowRuns) Start(ctx context.Context, in ports.StartWorkflowRequest) (ports.StartedRun, error) {
	envUID, err := parseRunUUID("environment", in.EnvironmentUID)
	if err != nil {
		return ports.StartedRun{}, err
	}
	opID, err := parseRunUUID("operation", in.OperationID)
	if err != nil {
		return ports.StartedRun{}, err
	}
	if !hexDigest.MatchString(in.RequestDigest) {
		return ports.StartedRun{}, invalidRun("request digest %q is not a hex SHA-256", in.RequestDigest)
	}
	if in.TenantID == "" || in.Revision < 1 {
		return ports.StartedRun{}, invalidRun("a workflow needs a tenant and a revision")
	}
	if len(in.Stages) < 1 || len(in.Stages) > ports.MaxWorkflowStages {
		return ports.StartedRun{}, invalidRun("a workflow has 1 to %d stages, not %d", ports.MaxWorkflowStages, len(in.Stages))
	}
	components := make([]string, len(in.Stages))
	deadlines := make([]int32, len(in.Stages))
	snapshots := make([][]byte, len(in.Stages))
	for i, st := range in.Stages {
		if !dnsLabel.MatchString(st.Component) {
			return ports.StartedRun{}, invalidRun("stage %d names component %q, not a DNS label", i+1, st.Component)
		}
		if deadlines[i], err = wholeSeconds(fmt.Sprintf("stage %d's active deadline", i+1), st.ActiveDeadline); err != nil {
			return ports.StartedRun{}, err
		}
		if len(st.Snapshot) == 0 {
			return ports.StartedRun{}, invalidRun("stage %d has no snapshot", i+1)
		}
		components[i], snapshots[i] = st.Component, st.Snapshot
	}
	outputDeadline, err := wholeSeconds("output deadline", in.OutputDeadline)
	if err != nil {
		return ports.StartedRun{}, err
	}
	retention, err := wholeSeconds("output retention", in.OutputRetention)
	if err != nil {
		return ports.StartedRun{}, err
	}
	if err := validateCapacity(in.CPUMillis, in.MemoryBytes, in.MaxOpenWorkflows); err != nil {
		return ports.StartedRun{}, err
	}
	row, err := generated.New().StartWorkflow(ctx, db.Generated(s.DB), generated.StartWorkflowParams{
		TenantID: in.TenantID, EnvironmentUid: envUID, OperationID: opID, RequestDigest: in.RequestDigest,
		Revision: in.Revision, Components: components, ActiveDeadlines: deadlines, Snapshots: snapshots,
		OutputDeadlineSeconds: outputDeadline, OutputRetentionSeconds: retention,
		CpuMillis: in.CPUMillis, MemoryBytes: in.MemoryBytes, MaxOpen: int32(in.MaxOpenWorkflows),
	})
	if err != nil {
		return ports.StartedRun{}, workflowRunError(fmt.Sprintf("start operation %s of environment %s", in.OperationID, in.EnvironmentUID), err)
	}
	return ports.StartedRun{Replayed: row.Replayed, WorkflowID: row.WorkflowID, RunID: row.RunID}, nil
}

// Retry starts a new attempt of a stage whose run ended as Failed or Cancelled and that the
// cell reported stopped with nothing running. The workflow holds its capacity again.
func (s *PostgresWorkflowRuns) Retry(ctx context.Context, in ports.RetryRunRequest) (ports.StartedRun, error) {
	prev, err := parseRunUUID("previous run", in.PreviousRunID)
	if err != nil {
		return ports.StartedRun{}, err
	}
	opID, err := parseRunUUID("operation", in.OperationID)
	if err != nil {
		return ports.StartedRun{}, err
	}
	if !hexDigest.MatchString(in.RequestDigest) {
		return ports.StartedRun{}, invalidRun("request digest %q is not a hex SHA-256", in.RequestDigest)
	}
	if in.TenantID == "" {
		return ports.StartedRun{}, invalidRun("a retry needs a tenant")
	}
	if err := validateCapacity(in.CPUMillis, in.MemoryBytes, in.MaxOpenWorkflows); err != nil {
		return ports.StartedRun{}, err
	}
	row, err := generated.New().RetryWorkflowRun(ctx, db.Generated(s.DB), generated.RetryWorkflowRunParams{
		TenantID: in.TenantID, PreviousRunID: prev, OperationID: opID, RequestDigest: in.RequestDigest,
		CpuMillis: in.CPUMillis, MemoryBytes: in.MemoryBytes, MaxOpen: int32(in.MaxOpenWorkflows),
	})
	if err != nil {
		return ports.StartedRun{}, workflowRunError("retry run "+in.PreviousRunID, err)
	}
	return ports.StartedRun{Replayed: row.Replayed, WorkflowID: row.WorkflowID, RunID: row.RunID}, nil
}

// Cancel moves a run that has not reached a terminal to Cancelling and tells the cell to
// stop it; it becomes Cancelled when the cell reports the stop with nothing running. A run
// already cancelling or terminal is returned as it is.
func (s *PostgresWorkflowRuns) Cancel(ctx context.Context, tenantID, runID string) (ports.WorkflowRun, error) {
	id, err := parseRunUUID("run", runID)
	if err != nil {
		return ports.WorkflowRun{}, err
	}
	if _, err := generated.New().CancelWorkflowRun(ctx, db.Generated(s.DB), generated.CancelWorkflowRunParams{TenantID: tenantID, RunID: id}); err != nil {
		return ports.WorkflowRun{}, workflowRunError("cancel run "+runID, err)
	}
	return s.Get(ctx, tenantID, runID)
}

// Resolve ends a run held as Unknown as Failed. It returns ErrRunTransitionNotAllowed for
// a run in any other state, except one it already resolved.
func (s *PostgresWorkflowRuns) Resolve(ctx context.Context, tenantID, runID string) (ports.WorkflowRun, error) {
	id, err := parseRunUUID("run", runID)
	if err != nil {
		return ports.WorkflowRun{}, err
	}
	if _, err := generated.New().ResolveWorkflowRun(ctx, db.Generated(s.DB), generated.ResolveWorkflowRunParams{TenantID: tenantID, RunID: id}); err != nil {
		return ports.WorkflowRun{}, workflowRunError("resolve run "+runID, err)
	}
	return s.Get(ctx, tenantID, runID)
}

// Get returns a run of the tenant.
func (s *PostgresWorkflowRuns) Get(ctx context.Context, tenantID, runID string) (ports.WorkflowRun, error) {
	id, err := parseRunUUID("run", runID)
	if err != nil {
		return ports.WorkflowRun{}, err
	}
	row, err := generated.New().GetWorkflowRun(ctx, db.Generated(s.DB), generated.GetWorkflowRunParams{TenantID: tenantID, RunID: id})
	if err != nil {
		return ports.WorkflowRun{}, workflowRunError("read run "+runID, err)
	}
	return workflowRunFromRow(row), nil
}

// getAcrossTenants reads a run on the worker pool.
func (s *PostgresWorkflowRuns) getAcrossTenants(ctx context.Context, id pgtype.UUID, runID string) (ports.WorkflowRun, error) {
	row, err := generated.New().GetWorkflowRunAcrossTenants(ctx, db.Generated(s.DB), id)
	if err != nil {
		return ports.WorkflowRun{}, workflowRunError("read run "+runID, err)
	}
	return workflowRunFromRow(generated.GetWorkflowRunRow(row)), nil
}

// DueInCell lists up to batch runs of the cell whose generation its agent has not
// acknowledged yet.
func (s *PostgresWorkflowRuns) DueInCell(ctx context.Context, cellID string, batch int32) ([]string, error) {
	if cellID == "" || batch < 1 {
		return nil, invalidRun("the due runs need a cell and a positive batch")
	}
	ids, err := generated.New().WorkflowRunsDueInCell(ctx, db.Generated(s.DB), generated.WorkflowRunsDueInCellParams{CellID: cellID, Batch: batch})
	if err != nil {
		return nil, workflowRunError("list the due runs of cell "+cellID, err)
	}
	return ids, nil
}

// Ack records that the cell's agent wrote generation of the run and read back the
// WorkflowRun with workflowRunUID. The first acknowledgement binds the UID.
func (s *PostgresWorkflowRuns) Ack(ctx context.Context, cellID, runID string, generation int, workflowRunUID string) (ports.WorkflowRun, error) {
	id, err := parseRunUUID("run", runID)
	if err != nil {
		return ports.WorkflowRun{}, err
	}
	if cellID == "" || (generation != ports.RunCellCreate && generation != ports.RunCellStop) {
		return ports.WorkflowRun{}, invalidRun("an acknowledgement needs a cell and generation %d or %d", ports.RunCellCreate, ports.RunCellStop)
	}
	if err := identity("WorkflowRun UID", workflowRunUID); err != nil {
		return ports.WorkflowRun{}, err
	}
	if _, err := generated.New().AckWorkflowRunInCell(ctx, db.Generated(s.DB), generated.AckWorkflowRunInCellParams{
		CellID: cellID, RunID: id, Generation: int16(generation), WorkflowRunUid: workflowRunUID,
	}); err != nil {
		return ports.WorkflowRun{}, workflowRunError(fmt.Sprintf("acknowledge generation %d of run %s", generation, runID), err)
	}
	return s.getAcrossTenants(ctx, id, runID)
}

// Report records what the cell read from the WorkflowRun bound to a run and decides the
// run from every fact recorded.
func (s *PostgresWorkflowRuns) Report(ctx context.Context, r ports.RunCellReport) (ports.WorkflowRun, error) {
	id, err := parseRunUUID("run", r.RunID)
	if err != nil {
		return ports.WorkflowRun{}, err
	}
	if r.CellID == "" {
		return ports.WorkflowRun{}, invalidRun("a report needs a cell")
	}
	if err := identity("WorkflowRun UID", r.WorkflowRunUID); err != nil {
		return ports.WorkflowRun{}, err
	}
	switch r.JobCondition {
	case ports.JobConditionNone, ports.JobConditionComplete, ports.JobConditionFailed:
	default:
		return ports.WorkflowRun{}, invalidRun("job condition %q", r.JobCondition)
	}
	var jobUID *string
	if r.JobUID != "" {
		if err := identity("Job UID", r.JobUID); err != nil {
			return ports.WorkflowRun{}, err
		}
		jobUID = &r.JobUID
	} else if r.JobCondition != ports.JobConditionNone || r.JobAbsent || len(r.Pods) > 0 {
		return ports.WorkflowRun{}, invalidRun("a report without a Job carries no Job condition, absence or pod")
	}
	podUIDs := make([]string, len(r.Pods))
	outcomes := make([]string, len(r.Pods))
	for i, p := range r.Pods {
		if err := identity("pod UID", p.UID); err != nil {
			return ports.WorkflowRun{}, err
		}
		if p.Outcome != ports.PodSucceeded && p.Outcome != ports.PodFailed {
			return ports.WorkflowRun{}, invalidRun("pod %s ended as %q", p.UID, p.Outcome)
		}
		podUIDs[i], outcomes[i] = p.UID, string(p.Outcome)
	}
	if _, err := generated.New().ReportWorkflowRunInCell(ctx, db.Generated(s.DB), generated.ReportWorkflowRunInCellParams{
		CellID: r.CellID, RunID: id, WorkflowRunUid: r.WorkflowRunUID, JobUid: jobUID,
		JobCondition: string(r.JobCondition), JobAbsent: r.JobAbsent, PodUids: podUIDs, PodOutcomes: outcomes,
		StoppedAbsent: r.StoppedAbsent,
	}); err != nil {
		return ports.WorkflowRun{}, workflowRunError("report run "+r.RunID, err)
	}
	return s.getAcrossTenants(ctx, id, r.RunID)
}

// GrantUpload reports whether the results service may authorize pod podUID of Job jobUID to
// upload the run's output: the run is Running or AwaitingOutput, the Job is the one bound
// to it, the pod was not reported failed and recorded nothing yet.
func (s *PostgresWorkflowRuns) GrantUpload(ctx context.Context, runID, jobUID, podUID string) (bool, error) {
	id, err := parseRunUUID("run", runID)
	if err != nil {
		return false, err
	}
	if err := identity("Job UID", jobUID); err != nil {
		return false, err
	}
	if err := identity("pod UID", podUID); err != nil {
		return false, err
	}
	ok, err := generated.New().GrantWorkflowRunUpload(ctx, db.Generated(s.DB), generated.GrantWorkflowRunUploadParams{
		RunID: id, JobUid: jobUID, PodUid: podUID,
	})
	if err != nil {
		return false, workflowRunError("grant an upload of run "+runID, err)
	}
	return ok, nil
}

// RecordOutput records the object a producer wrote under its own key, as the results
// service read it back, and decides the run. Recording the same object again returns the
// same output ID; another object for the same pod or key returns ErrRunIntegrity.
func (s *PostgresWorkflowRuns) RecordOutput(ctx context.Context, o ports.RunOutput) (string, error) {
	id, err := parseRunUUID("run", o.RunID)
	if err != nil {
		return "", err
	}
	if err := identity("Job UID", o.JobUID); err != nil {
		return "", err
	}
	if err := identity("pod UID", o.PodUID); err != nil {
		return "", err
	}
	if o.ObjectKey == "" || len(o.ObjectKey) > 1024 || o.ObjectVersion == "" || len(o.ObjectVersion) > 1024 {
		return "", invalidRun("an output needs an object key and version of 1 to 1024 bytes")
	}
	if !hexDigest.MatchString(o.Digest) || !hexDigest.MatchString(o.DeclaredDigest) {
		return "", invalidRun("an output's digests are hex SHA-256")
	}
	if o.SizeBytes < 0 || o.DeclaredSize < 0 {
		return "", invalidRun("an output's sizes are not negative")
	}
	outputID, err := generated.New().RecordWorkflowRunOutput(ctx, db.Generated(s.DB), generated.RecordWorkflowRunOutputParams{
		RunID: id, JobUid: o.JobUID, PodUid: o.PodUID, ObjectKey: o.ObjectKey, ObjectVersion: o.ObjectVersion,
		SizeBytes: o.SizeBytes, Digest: o.Digest, DeclaredSize: o.DeclaredSize, DeclaredDigest: o.DeclaredDigest,
	})
	if err != nil {
		return "", workflowRunError("record an output of run "+o.RunID, err)
	}
	return outputID, nil
}

// TickOutputDeadline counts the output deadline of a run in AwaitingOutput: the time since
// the last count, up to maxStep, only while the cell's last report is at most maxStep old.
// The run fails once the count reaches the plan's deadline with no eligible output.
func (s *PostgresWorkflowRuns) TickOutputDeadline(ctx context.Context, runID string, maxStep time.Duration) (ports.WorkflowRun, error) {
	id, err := parseRunUUID("run", runID)
	if err != nil {
		return ports.WorkflowRun{}, err
	}
	if maxStep < time.Millisecond {
		return ports.WorkflowRun{}, invalidRun("the deadline step %s is below a millisecond", maxStep)
	}
	if _, err := generated.New().TickWorkflowRunOutputDeadline(ctx, db.Generated(s.DB), generated.TickWorkflowRunOutputDeadlineParams{
		RunID: id, MaxStepMs: maxStep.Milliseconds(),
	}); err != nil {
		return ports.WorkflowRun{}, workflowRunError("count the output deadline of run "+runID, err)
	}
	return s.getAcrossTenants(ctx, id, runID)
}

func workflowRunFromRow(r generated.GetWorkflowRunRow) ports.WorkflowRun {
	return ports.WorkflowRun{
		RunID: r.RunID, TenantID: r.TenantID, WorkflowID: r.WorkflowID, Stage: int(r.Stage), Attempt: int(r.Attempt),
		PreviousRunID: r.PreviousRunID, InputOutputID: r.InputOutputID, EnvironmentUID: r.EnvironmentUid,
		Component: r.Component, CellID: r.CellID, PlacementEpoch: r.PlacementEpoch,
		State: ports.WorkflowRunState(r.State), UnknownReason: r.UnknownReason, FailureReason: r.FailureReason,
		CellGeneration: int(r.CellGeneration), CellAckedGeneration: int(r.CellAckedGeneration),
		WorkflowRunUID: r.WorkflowRunUid, JobUID: r.JobUid, JobCondition: ports.JobCondition(r.JobCondition),
		JobAbsent: r.JobAbsent, StoppedAbsent: r.StoppedAbsent, WinnerOutputID: r.WinnerOutputID,
	}
}
