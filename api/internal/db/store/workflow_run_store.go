// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// PostgresWorkflowRuns stores single executions of agentic workflows (migrations 000108 to
// 000112, phase 6.1 of #1062; formal/runs). Every write is a call to one of the migrations'
// functions, which hold the rules of each transition; the serving roles can only read the
// tables. Start, Retry, Cancel and Resolve run on the request role, in the tenant's scope,
// on whatever DB they are given (a transaction or a pool). The other writes run on the
// worker role that serves the cells' agents, the start gate and the results service, one
// function per transaction.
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
	"LW009": ports.ErrRunBusy,
	"LW010": ports.ErrRunPlacementMoved,
	// lock_not_available: a row lock waited past the lock_timeout of a function.
	"55P03": ports.ErrRunBusy,
	// deadlock_detected: two transactions that each made more than one request waited on
	// each other's locks; the one PostgreSQL rolled back can run again from the start.
	"40P01": ports.ErrRunBusy,
	"LD007": ports.ErrRunWorkerCallNotAlone,
	// The environment left Serving after a database restore (migration 000104).
	"LD020": ports.ErrRunEnvironmentRecovering,
}

func workflowRunError(what string, err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("workflow runs: %s: %w", what, ports.ErrRunNotFound)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		// Two outputs of one key, written by runs of different workflows at once: each
		// function checks the key under its own workflow's lock, so the second writer meets
		// the unique key instead of the check (LW004 when the writes do not overlap).
		if pgErr.Code == "23505" && pgErr.ConstraintName == "workflow_run_outputs_key" {
			return fmt.Errorf("workflow runs: %s: another object holds the output key: %w", what, ports.ErrRunIntegrity)
		}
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

func validateLimit(maxOpen int) error {
	if maxOpen < 0 || maxOpen > 1<<31-1 {
		return invalidRun("the open workflow limit %d is out of range", maxOpen)
	}
	return nil
}

// optionalIdentity is a UID the cell may leave out: nil when empty.
func optionalIdentity(what, s string) (*string, error) {
	if s == "" {
		return nil, nil
	}
	if err := identity(what, s); err != nil {
		return nil, err
	}
	return &s, nil
}

// Start starts a workflow: the snapshots of its stages and its first run, which holds the
// first stage's capacity. A request whose operation ID already started a workflow gets its
// first run back (Replayed) when its digest matches, and ErrRunRequestConflict when it does
// not. A request behind another one with the same identity gets ErrRunBusy once the wait
// for its lock runs out.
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
	n := len(in.Stages)
	components, snapshots := make([]string, n), make([][]byte, n)
	deadlines, cpus, mems := make([]int32, n), make([]int64, n), make([]int64, n)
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
		if st.CPUMillis < 0 || st.MemoryBytes < 0 {
			return ports.StartedRun{}, invalidRun("stage %d's capacity %dm CPU, %d bytes is negative", i+1, st.CPUMillis, st.MemoryBytes)
		}
		components[i], snapshots[i], cpus[i], mems[i] = st.Component, st.Snapshot, st.CPUMillis, st.MemoryBytes
	}
	slot := in.DeadlineSlot
	if slot < time.Second || slot > time.Hour || slot%time.Millisecond != 0 {
		return ports.StartedRun{}, invalidRun("the deadline slot %s is not whole milliseconds from 1s to 1h", slot)
	}
	if in.OutputDeadline <= 0 {
		return ports.StartedRun{}, invalidRun("the output deadline %s is not positive", in.OutputDeadline)
	}
	slots := 1 + (in.OutputDeadline-1)/slot // rounds up without overflowing for any positive deadline
	if slots > 1<<31-1 {
		return ports.StartedRun{}, invalidRun("the output deadline %s is too long", in.OutputDeadline)
	}
	retention, err := wholeSeconds("output retention", in.OutputRetention)
	if err != nil {
		return ports.StartedRun{}, err
	}
	if err := validateLimit(in.MaxOpenWorkflows); err != nil {
		return ports.StartedRun{}, err
	}
	row, err := generated.New().StartWorkflow(ctx, db.Generated(s.DB), generated.StartWorkflowParams{
		TenantID: in.TenantID, EnvironmentUid: envUID, OperationID: opID, RequestDigest: in.RequestDigest,
		Revision: in.Revision, Components: components, ActiveDeadlines: deadlines, CpuMillis: cpus,
		MemoryBytes: mems, Snapshots: snapshots, OutputDeadlineSlots: int32(slots),
		DeadlineSlotMs: int32(slot / time.Millisecond), OutputRetentionSeconds: retention,
		MaxOpen: int32(in.MaxOpenWorkflows),
	})
	if err != nil {
		return ports.StartedRun{}, workflowRunError(fmt.Sprintf("start operation %s of environment %s", in.OperationID, in.EnvironmentUID), err)
	}
	return ports.StartedRun{Replayed: row.Replayed, WorkflowID: row.WorkflowID, RunID: row.RunID}, nil
}

// Retry starts a new attempt of a stage whose run ended as Failed or Cancelled and gave its
// capacity back, in the same placement. It returns ErrRunPlacementMoved once the
// environment's placement moved since the previous attempt.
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
	if err := validateLimit(in.MaxOpenWorkflows); err != nil {
		return ports.StartedRun{}, err
	}
	row, err := generated.New().RetryWorkflowRun(ctx, db.Generated(s.DB), generated.RetryWorkflowRunParams{
		TenantID: in.TenantID, PreviousRunID: prev, OperationID: opID, RequestDigest: in.RequestDigest,
		MaxOpen: int32(in.MaxOpenWorkflows),
	})
	if err != nil {
		return ports.StartedRun{}, workflowRunError("retry run "+in.PreviousRunID, err)
	}
	return ports.StartedRun{Replayed: row.Replayed, WorkflowID: row.WorkflowID, RunID: row.RunID}, nil
}

// Cancel moves a run that has not reached a terminal to Cancelling and tells the cell to
// stop it; it becomes Cancelled when the cell reports the stop. A run already cancelling or
// terminal is returned as it is.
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

// Resolve ends a run held as Unknown as Failed, once nothing can still prove a success. It
// returns ErrRunTransitionNotAllowed otherwise, except for a run it already resolved.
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

// GetAcrossTenants reads a run on the worker pool.
func (s *PostgresWorkflowRuns) GetAcrossTenants(ctx context.Context, runID string) (ports.WorkflowRun, error) {
	id, err := parseRunUUID("run", runID)
	if err != nil {
		return ports.WorkflowRun{}, err
	}
	row, err := generated.New().GetWorkflowRunAcrossTenants(ctx, db.Generated(s.DB), id)
	if err != nil {
		return ports.WorkflowRun{}, workflowRunError("read run "+runID, err)
	}
	return workflowRunFromRow(generated.GetWorkflowRunRow(row)), nil
}

// DueInCell lists up to batch runs of the cell whose generation its agent has not
// acknowledged yet, oldest first.
func (s *PostgresWorkflowRuns) DueInCell(ctx context.Context, cellID string, batch int) ([]ports.DueRun, error) {
	if cellID == "" || batch < 1 || batch > 1000 {
		return nil, invalidRun("the due runs need a cell and a batch of 1 to 1000")
	}
	rows, err := generated.New().WorkflowRunsDueInCell(ctx, db.Generated(s.DB), generated.WorkflowRunsDueInCellParams{CellID: cellID, Batch: int32(batch)})
	if err != nil {
		return nil, workflowRunError("list the due runs of cell "+cellID, err)
	}
	out := make([]ports.DueRun, len(rows))
	for i, r := range rows {
		out[i] = ports.DueRun{
			RunID: r.RunID, TenantID: r.TenantID, WorkflowID: r.WorkflowID, Stage: int(r.Stage), Attempt: int(r.Attempt),
			EnvironmentUID: r.EnvironmentUid, Component: r.Component, Generation: int(r.CellGeneration),
			ActiveDeadlineSeconds: int(r.ActiveDeadlineSeconds), DeadlineSlot: time.Duration(r.DeadlineSlotMs) * time.Millisecond,
			Snapshot: r.Snapshot, SnapshotDigest: r.SnapshotDigest, InputObjectKey: r.InputObjectKey,
			InputObjectVersion: r.InputObjectVersion, InputDigest: r.InputDigest,
		}
	}
	return out, nil
}

// maxRunBatch bounds the rows one listing of the results service returns.
const maxRunBatch = 1000

func validGeneration(g int) bool { return g == ports.RunCellCreate || g == ports.RunCellStop }

// Ack records that the cell's agent wrote generation of the run and read back the
// WorkflowRun with workflowRunUID, which a stop written by the run's label when the
// WorkflowRun is gone leaves empty. The first UID binds.
func (s *PostgresWorkflowRuns) Ack(ctx context.Context, cellID, runID string, generation int, workflowRunUID string) (ports.WorkflowRun, error) {
	id, err := parseRunUUID("run", runID)
	if err != nil {
		return ports.WorkflowRun{}, err
	}
	if cellID == "" || !validGeneration(generation) {
		return ports.WorkflowRun{}, invalidRun("an acknowledgement needs a cell and generation %d or %d", ports.RunCellCreate, ports.RunCellStop)
	}
	uid, err := optionalIdentity("WorkflowRun UID", workflowRunUID)
	if err != nil {
		return ports.WorkflowRun{}, err
	}
	if uid == nil && generation == ports.RunCellCreate {
		return ports.WorkflowRun{}, invalidRun("the acknowledgement of a create carries the WorkflowRun's UID")
	}
	if _, err := generated.New().AckWorkflowRunCell(ctx, db.Generated(s.DB), generated.AckWorkflowRunCellParams{
		CellID: cellID, RunID: id, Generation: int16(generation), WorkflowRunUid: uid,
	}); err != nil {
		return ports.WorkflowRun{}, workflowRunError(fmt.Sprintf("acknowledge generation %d of run %s", generation, runID), err)
	}
	return s.GetAcrossTenants(ctx, runID)
}

// Admit is the start gate: whether pod podUID of Job jobUID may run the program of the run.
// The answer is recorded before it is returned.
func (s *PostgresWorkflowRuns) Admit(ctx context.Context, runID, jobUID, podUID string) (bool, error) {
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
	ok, err := generated.New().AdmitWorkflowRunPod(ctx, db.Generated(s.DB), generated.AdmitWorkflowRunPodParams{RunID: id, JobUid: jobUID, PodUid: podUID})
	if err != nil {
		return false, workflowRunError("admit pod "+podUID+" of run "+runID, err)
	}
	return ok, nil
}

// Report records what the cell observed of a run and decides the run from every fact
// recorded. It returns what the API did with the report.
func (s *PostgresWorkflowRuns) Report(ctx context.Context, r ports.RunCellReport) (ports.RunReportOutcome, error) {
	id, err := parseRunUUID("run", r.RunID)
	if err != nil {
		return "", err
	}
	reportID, err := parseRunUUID("report", r.ReportID)
	if err != nil {
		return "", err
	}
	if r.CellID == "" || !validGeneration(r.Generation) {
		return "", invalidRun("a report needs a cell and generation %d or %d", ports.RunCellCreate, ports.RunCellStop)
	}
	var uids [4]*string
	for i, f := range []struct{ what, v string }{
		{"WorkflowRun UID", r.WorkflowRunUID}, {"persisted Job UID", r.PersistedJobUID},
		{"Job at the run's name", r.JobAtName}, {"Job of the condition", r.ConditionOf},
	} {
		if uids[i], err = optionalIdentity(f.what, f.v); err != nil {
			return "", err
		}
	}
	switch r.JobCondition {
	case ports.JobConditionNone, ports.JobConditionComplete, ports.JobConditionFailed:
	default:
		return "", invalidRun("job condition %q", r.JobCondition)
	}
	if (r.JobCondition != ports.JobConditionNone) != (r.ConditionOf != "") {
		return "", invalidRun("a Job condition names its Job, and only a condition does")
	}
	podUIDs, podJobs, outcomes := make([]string, len(r.Pods)), make([]string, len(r.Pods)), make([]string, len(r.Pods))
	for i, p := range r.Pods {
		if err := identity("pod UID", p.UID); err != nil {
			return "", err
		}
		if err := identity("pod's Job UID", p.JobUID); err != nil {
			return "", err
		}
		switch p.Outcome {
		case ports.PodSucceeded, ports.PodFailed, ports.PodLost:
		default:
			return "", invalidRun("pod %s ended as %q", p.UID, p.Outcome)
		}
		podUIDs[i], podJobs[i], outcomes[i] = p.UID, p.JobUID, string(p.Outcome)
	}
	outcome, err := generated.New().ReportWorkflowRunCell(ctx, db.Generated(s.DB), generated.ReportWorkflowRunCellParams{
		CellID: r.CellID, RunID: id, Generation: int16(r.Generation), ReportID: reportID, StampSlot: r.StampSlot,
		WorkflowRunUid: uids[0], PersistedJobUid: uids[1], JobAtName: uids[2], JobCondition: string(r.JobCondition),
		ConditionOf: uids[3], ConditionLost: r.ConditionLost, PodUids: podUIDs, PodJobs: podJobs, PodOutcomes: outcomes,
	})
	if err != nil {
		return "", workflowRunError("report run "+r.RunID, err)
	}
	return ports.RunReportOutcome(outcome), nil
}

// GrantUpload reports whether the results service may authorize pod podUID of Job jobUID to
// upload the run's output, recording the upload intent first.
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

// MaySeal reports whether the results service may take the empty key of pod podUID with its
// own conditional create.
func (s *PostgresWorkflowRuns) MaySeal(ctx context.Context, runID, podUID string) (bool, error) {
	id, err := parseRunUUID("run", runID)
	if err != nil {
		return false, err
	}
	if err := identity("pod UID", podUID); err != nil {
		return false, err
	}
	ok, err := generated.New().MaySealWorkflowRunKey(ctx, db.Generated(s.DB), generated.MaySealWorkflowRunKeyParams{RunID: id, PodUid: podUID})
	if err != nil {
		return false, workflowRunError("ask to seal the key of pod "+podUID+" of run "+runID, err)
	}
	return ok, nil
}

// Seal records that the results service's own create holds the key of pod podUID, and
// decides the run. It returns ErrRunTransitionNotAllowed when the seal is not allowed.
func (s *PostgresWorkflowRuns) Seal(ctx context.Context, runID, podUID string) error {
	id, err := parseRunUUID("run", runID)
	if err != nil {
		return err
	}
	if err := identity("pod UID", podUID); err != nil {
		return err
	}
	if err := generated.New().SealWorkflowRunKey(ctx, db.Generated(s.DB), generated.SealWorkflowRunKeyParams{RunID: id, PodUid: podUID}); err != nil {
		return workflowRunError("seal the key of pod "+podUID+" of run "+runID, err)
	}
	return nil
}

// CollectOutput marks a losing output collected, so the results service may replace it with
// a tombstone. It returns false for an output the collection must keep.
func (s *PostgresWorkflowRuns) CollectOutput(ctx context.Context, outputID string) (bool, error) {
	id, err := parseRunUUID("output", outputID)
	if err != nil {
		return false, err
	}
	ok, err := generated.New().CollectWorkflowRunOutput(ctx, db.Generated(s.DB), id)
	if err != nil {
		return false, workflowRunError("collect output "+outputID, err)
	}
	return ok, nil
}

// Probe records a completed probe of the results service: it read the store and the output
// deadline may count this slot.
func (s *PostgresWorkflowRuns) Probe(ctx context.Context) error {
	if err := generated.New().ProbeWorkflowResults(ctx, db.Generated(s.DB)); err != nil {
		return workflowRunError("record a probe of the results service", err)
	}
	return nil
}

// TickDeadline evaluates the output deadline of a run for the last slot that ended, once,
// and decides the run.
func (s *PostgresWorkflowRuns) TickDeadline(ctx context.Context, runID string) (ports.WorkflowRun, error) {
	id, err := parseRunUUID("run", runID)
	if err != nil {
		return ports.WorkflowRun{}, err
	}
	if _, err := generated.New().TickWorkflowRunDeadline(ctx, db.Generated(s.DB), id); err != nil {
		return ports.WorkflowRun{}, workflowRunError("count the output deadline of run "+runID, err)
	}
	return s.GetAcrossTenants(ctx, runID)
}

// AwaitingOutput lists the runs whose output deadline the worker counts.
func (s *PostgresWorkflowRuns) AwaitingOutput(ctx context.Context) ([]string, error) {
	ids, err := generated.New().WorkflowRunsAwaitingOutput(ctx, db.Generated(s.DB))
	if err != nil {
		return nil, workflowRunError("list the runs awaiting their output", err)
	}
	return ids, nil
}

func workflowRunFromRow(r generated.GetWorkflowRunRow) ports.WorkflowRun {
	return ports.WorkflowRun{
		RunID: r.RunID, TenantID: r.TenantID, WorkflowID: r.WorkflowID, Stage: int(r.Stage), Attempt: int(r.Attempt),
		PreviousRunID: r.PreviousRunID, InputOutputID: r.InputOutputID, EnvironmentUID: r.EnvironmentUid,
		Component: r.Component, CellID: r.CellID, PlacementEpoch: r.PlacementEpoch,
		State: ports.WorkflowRunState(r.State), UnknownReason: r.UnknownReason, FailureReason: r.FailureReason,
		CellGeneration: int(r.CellGeneration), CellAckedGeneration: int(r.CellAckedGeneration),
		WorkflowRunUID: r.WorkflowRunUid, JobUID: r.JobUid, JobCondition: ports.JobCondition(r.JobCondition),
		JobGone: r.JobGone, RunGone: r.RunGone, ConditionLost: r.ConditionLost, NameEmpty: r.NameEmpty,
		DeadlineCredit: int(r.DeadlineCredit), DeadlineExpired: r.DeadlineExpired, WinnerOutputID: r.WinnerOutputID,
		ReservationReleased: r.ReservationReleased,
	}
}

// OpenIntents lists at most batch upload intents the results service has not resolved,
// oldest first.
func (s *PostgresWorkflowRuns) OpenIntents(ctx context.Context, batch int) ([]ports.RunIntent, error) {
	if batch < 1 || batch > maxRunBatch {
		return nil, invalidRun("a batch is 1 to %d", maxRunBatch)
	}
	rows, err := generated.New().WorkflowRunOpenIntents(ctx, db.Generated(s.DB), int32(batch))
	if err != nil {
		return nil, workflowRunError("list the open upload intents", err)
	}
	out := make([]ports.RunIntent, 0, len(rows))
	for _, r := range rows {
		out = append(out, ports.RunIntent{RunID: r.RunID, TenantID: r.TenantID, JobUID: r.JobUid, PodUID: r.PodUid})
	}
	return out, nil
}

// OutputsToCollect lists at most batch losing outputs of ended runs that do not hold a
// recorded tombstone yet.
func (s *PostgresWorkflowRuns) OutputsToCollect(ctx context.Context, batch int) ([]ports.RunOutputToCollect, error) {
	if batch < 1 || batch > maxRunBatch {
		return nil, invalidRun("a batch is 1 to %d", maxRunBatch)
	}
	rows, err := generated.New().WorkflowRunOutputsToCollect(ctx, db.Generated(s.DB), int32(batch))
	if err != nil {
		return nil, workflowRunError("list the outputs to collect", err)
	}
	out := make([]ports.RunOutputToCollect, 0, len(rows))
	for _, r := range rows {
		out = append(out, ports.RunOutputToCollect{
			OutputID: r.OutputID, RunID: r.RunID, TenantID: r.TenantID, PodUID: r.PodUid,
			ObjectKey: r.ObjectKey, ObjectVersion: r.ObjectVersion, Collected: r.Collected,
		})
	}
	return out, nil
}

// Output returns a recorded output; ErrRunNotFound when there is none.
func (s *PostgresWorkflowRuns) Output(ctx context.Context, outputID string) (ports.RecordedRunOutput, error) {
	id, err := parseRunUUID("output", outputID)
	if err != nil {
		return ports.RecordedRunOutput{}, err
	}
	r, err := generated.New().GetWorkflowRunOutput(ctx, db.Generated(s.DB), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ports.RecordedRunOutput{}, fmt.Errorf("output %s: %w", outputID, ports.ErrRunNotFound)
	}
	if err != nil {
		return ports.RecordedRunOutput{}, workflowRunError("read output "+outputID, err)
	}
	return ports.RecordedRunOutput{OutputID: r.OutputID, TenantID: r.TenantID, RunOutput: ports.RunOutput{
		RunID: r.RunID, JobUID: r.JobUid, PodUID: r.PodUid, ObjectKey: r.ObjectKey, ObjectVersion: r.ObjectVersion,
		SizeBytes: r.SizeBytes, Digest: r.Digest, DeclaredSize: r.DeclaredSize, DeclaredDigest: r.DeclaredDigest,
	}}, nil
}

// Tombstoned records that the key of a collected output holds the results service's
// tombstone and the losing version is gone. It returns ErrRunTransitionNotAllowed for an
// output that was not collected.
func (s *PostgresWorkflowRuns) Tombstoned(ctx context.Context, outputID string) error {
	id, err := parseRunUUID("output", outputID)
	if err != nil {
		return err
	}
	if err := generated.New().TombstoneWorkflowRunOutput(ctx, db.Generated(s.DB), id); err != nil {
		return workflowRunError("record the tombstone of output "+outputID, err)
	}
	return nil
}
