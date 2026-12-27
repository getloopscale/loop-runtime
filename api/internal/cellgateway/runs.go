// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// WorkflowRuns is what the gateway asks of the store of workflow runs (phase 6.1 of #1062;
// store.PostgresWorkflowRuns). Every call that acts on a run names the cell the request was
// authenticated as, or is preceded by a check that the run is in it.
type WorkflowRuns interface {
	DueInCell(ctx context.Context, cellID string, batch int) ([]ports.DueRun, error)
	OpenInCell(ctx context.Context, cellID, afterRunID string, batch int) ([]ports.OpenRun, error)
	Ack(ctx context.Context, cellID, runID string, generation int, workflowRunUID string) (ports.WorkflowRun, error)
	Report(ctx context.Context, r ports.RunCellReport) (ports.RunReportOutcome, error)
	Admit(ctx context.Context, runID, jobUID, podUID string) (bool, error)
	GetAcrossTenants(ctx context.Context, runID string) (ports.WorkflowRun, error)
}

// runRefusals maps each refusal of the store to the answer the agent acts on. Any other
// error is the store failing, and the agent sends the same request again. A run busy under
// another request's lock, or in an environment that recovers from a restore, is unavailable
// too: the same request can succeed later.
var runRefusals = []struct {
	err    error
	status int
	code   string
}{
	{ports.ErrRunInvalidRequest, http.StatusBadRequest, cellapi.CodeInvalidRequest},
	{ports.ErrRunNotFound, http.StatusNotFound, cellapi.CodeRunNotFound},
	{ports.ErrRunIntegrity, http.StatusConflict, cellapi.CodeRunIntegrity},
}

func (cfg Config) answerRun(w http.ResponseWriter, r *http.Request, action string, err error, write func()) {
	if err == nil {
		write()
		return
	}
	for _, refusal := range runRefusals {
		if errors.Is(err, refusal.err) {
			cfg.writeError(w, refusal.status, refusal.code, err.Error())
			return
		}
	}
	id, _ := IdentityFrom(r.Context())
	if errors.Is(err, ports.ErrRunBusy) || errors.Is(err, ports.ErrRunEnvironmentRecovering) {
		w.Header().Set("Retry-After", "1")
	} else {
		cfg.Logger.Error("cell gateway: "+action, "cell_id", id.CellID, "run_id", r.PathValue("id"), "error", err)
	}
	cfg.writeError(w, http.StatusServiceUnavailable, cellapi.CodeUnavailable, "the store of workflow runs is unavailable: "+action)
}

// runsDue hands the cell the runs whose generation its agent has not acknowledged. A stop
// carries the Job UID the API bound: the agent's only live source of it once the WorkflowRun
// is gone (#1361). It is read after the list, and stays what it was then: the API binds a
// Job only to a run in Pending, and a run leaves Pending before its stop is due.
func (cfg Config) runsDue(w http.ResponseWriter, r *http.Request) {
	id, _ := IdentityFrom(r.Context())
	var req cellapi.RunsDueRequest
	if !cfg.decode(w, r, "runs due request", &req) {
		return
	}
	if req.Batch < 1 || req.Batch > cfg.MaxBatch {
		cfg.writeError(w, http.StatusBadRequest, cellapi.CodeInvalidRequest, fmt.Sprintf("batch %d is outside 1 to %d", req.Batch, cfg.MaxBatch))
		return
	}
	due, err := cfg.Runs.DueInCell(r.Context(), id.CellID, int(req.Batch))
	if err != nil {
		cfg.answerRun(w, r, "list the due runs", err, nil)
		return
	}
	out := cellapi.RunsDueResponse{Runs: make([]cellapi.RunCommand, 0, len(due))}
	for _, d := range due {
		cmd := cellapi.RunCommand{
			RunID: d.RunID, TenantID: d.TenantID, WorkflowID: d.WorkflowID, Stage: d.Stage, Attempt: d.Attempt,
			EnvironmentUID: d.EnvironmentUID, Component: d.Component, Generation: d.Generation,
			ActiveDeadlineSeconds: d.ActiveDeadlineSeconds, DeadlineSlotMillis: int64(d.DeadlineSlot / time.Millisecond),
			Snapshot: d.Snapshot, SnapshotDigest: d.SnapshotDigest,
		}
		if d.InputObjectKey != "" {
			cmd.Input = &cellapi.RunInput{ObjectKey: d.InputObjectKey, ObjectVersion: d.InputObjectVersion, Digest: d.InputDigest}
		}
		if d.Generation == ports.RunCellStop {
			run, err := cfg.Runs.GetAcrossTenants(r.Context(), d.RunID)
			if err != nil {
				cfg.answerRun(w, r, "read a due run's bound Job", err, nil)
				return
			}
			cmd.BoundJobUID = run.JobUID
		}
		out.Runs = append(out.Runs, cmd)
	}
	cfg.writeJSON(w, http.StatusOK, out)
}

// runsOpen hands the cell one page of its runs that still hold their capacity. The agent
// keeps no record of its own: a run whose WorkflowRun is gone, reported after the agent
// restarted, is known to it only from here.
func (cfg Config) runsOpen(w http.ResponseWriter, r *http.Request) {
	id, _ := IdentityFrom(r.Context())
	var req cellapi.RunsOpenRequest
	if !cfg.decode(w, r, "open runs request", &req) {
		return
	}
	if req.Batch < 1 || req.Batch > cfg.MaxBatch {
		cfg.writeError(w, http.StatusBadRequest, cellapi.CodeInvalidRequest, fmt.Sprintf("batch %d is outside 1 to %d", req.Batch, cfg.MaxBatch))
		return
	}
	open, err := cfg.Runs.OpenInCell(r.Context(), id.CellID, req.AfterRunID, int(req.Batch))
	cfg.answerRun(w, r, "list the open runs", err, func() {
		out := cellapi.RunsOpenResponse{Runs: make([]cellapi.OpenRun, len(open))}
		for i, o := range open {
			out.Runs[i] = cellapi.OpenRun{
				RunID: o.RunID, Generation: o.Generation, AckedGeneration: o.AckedGeneration, BoundJobUID: o.JobUID,
				DeadlineSlotMillis: int64(o.DeadlineSlot / time.Millisecond),
			}
		}
		cfg.writeJSON(w, http.StatusOK, out)
	})
}

// acknowledgeRun records that the agent wrote a generation of the run. The same
// acknowledgement sent again, after its answer was lost, is taken again.
func (cfg Config) acknowledgeRun(w http.ResponseWriter, r *http.Request) {
	id, _ := IdentityFrom(r.Context())
	var req cellapi.RunAcknowledgement
	if !cfg.decode(w, r, "run acknowledgement", &req) {
		return
	}
	_, err := cfg.Runs.Ack(r.Context(), id.CellID, r.PathValue("id"), req.Generation, req.WorkflowRunUID)
	cfg.answerRun(w, r, "acknowledge a run", err, func() {
		cfg.writeJSON(w, http.StatusOK, cellapi.OutcomeResponse{Outcome: cellapi.OutcomeAcknowledged})
	})
}

// reportRun records what the cell observed of a run. Ahead and stale are answers, not
// refusals: the agent reports its latest facts again after ahead, and drops a stale one.
func (cfg Config) reportRun(w http.ResponseWriter, r *http.Request) {
	id, _ := IdentityFrom(r.Context())
	var req cellapi.RunReport
	if !cfg.decode(w, r, "run report", &req) {
		return
	}
	if len(req.Pods) > cellapi.MaxRunPods {
		cfg.writeError(w, http.StatusBadRequest, cellapi.CodeInvalidRequest, fmt.Sprintf("%d pods, above %d", len(req.Pods), cellapi.MaxRunPods))
		return
	}
	pods := make([]ports.RunPodReport, len(req.Pods))
	for i, p := range req.Pods {
		pods[i] = ports.RunPodReport{UID: p.UID, JobUID: p.JobUID, Outcome: ports.PodOutcome(p.Outcome)}
	}
	outcome, err := cfg.Runs.Report(r.Context(), ports.RunCellReport{
		CellID: id.CellID, RunID: r.PathValue("id"), Generation: req.Generation, ReportID: req.ReportID,
		StampSlot: req.StampSlot, WorkflowRunUID: req.WorkflowRunUID, PersistedJobUID: req.PersistedJobUID,
		JobAtName: req.JobAtName, JobCondition: ports.JobCondition(req.JobCondition), ConditionOf: req.ConditionOf,
		ConditionLost: req.ConditionLost, Pods: pods,
	})
	cfg.answerRun(w, r, "report a run", err, func() {
		cfg.writeJSON(w, http.StatusOK, cellapi.OutcomeResponse{Outcome: string(outcome)})
	})
}

// admitRun is the start gate for a pod the cell's run gate authenticated. The store's gate
// does not know cells, so the run must be in the cell of the certificate first: a cell never
// admits a pod of another cell's run. The run's cell does not change.
func (cfg Config) admitRun(w http.ResponseWriter, r *http.Request) {
	id, _ := IdentityFrom(r.Context())
	var req cellapi.RunAdmission
	if !cfg.decode(w, r, "run admission", &req) {
		return
	}
	run, err := cfg.Runs.GetAcrossTenants(r.Context(), r.PathValue("id"))
	if err == nil && run.CellID != id.CellID {
		err = fmt.Errorf("run %s is in cell %s, not %s: %w", run.RunID, run.CellID, id.CellID, ports.ErrRunNotFound)
	}
	if err != nil {
		cfg.answerRun(w, r, "read the run of an admission", err, nil)
		return
	}
	admitted, err := cfg.Runs.Admit(r.Context(), run.RunID, req.JobUID, req.PodUID)
	cfg.answerRun(w, r, "admit a pod", err, func() {
		cfg.writeJSON(w, http.StatusOK, cellapi.RunAdmissionResponse{Admitted: admitted})
	})
}
