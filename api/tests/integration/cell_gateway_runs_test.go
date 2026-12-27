// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// The agent's client against the gateway as the API serves it, on the worker pool, over
// mutual TLS and the store of workflow runs in PostgreSQL: a run goes from its create to its
// Cancelled through the cell's routes only (RunCommands.tla). The stop carries the Job UID
// the API bound; a report ahead of its acknowledgement leaves no state and the same facts
// reported again after it are taken; another cell reaches neither the run nor its gate.
func TestCellGatewayCarriesARunFromItsCreateToItsCancelled(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "gateway-run")
	gw := startCellGatewayOnWorker(t, f.worker, wfrCell, "cell-1")
	client, other := gw.cellAPIClient(t, wfrCell), gw.cellAPIClient(t, "cell-1")
	ctx := context.Background()

	due := dueRun(t, client, started.RunID)
	sum := sha256.Sum256(due.Snapshot)
	if due.Generation != cellapi.RunGenerationCreate || due.BoundJobUID != "" || due.Input != nil ||
		hex.EncodeToString(sum[:]) != due.SnapshotDigest || due.ActiveDeadlineSeconds != 600 || due.DeadlineSlotMillis != 10000 {
		t.Fatalf("the create = %+v, want generation 1 of a first stage with its snapshot's digest", due)
	}
	if runs, err := other.RunsDue(ctx, 8); err != nil || len(runs) != 0 {
		t.Fatalf("cell-1's due runs = %+v, %v; want none", runs, err)
	}
	ack := cellapi.RunAcknowledgement{Generation: cellapi.RunGenerationCreate, WorkflowRunUID: wrUID(started.RunID)}
	if err := other.AcknowledgeRun(ctx, started.RunID, ack); cellapi.CodeOf(err) != cellapi.CodeRunNotFound {
		t.Fatalf("cell-1 acknowledged cell-0's run: %v, want %s", err, cellapi.CodeRunNotFound)
	}
	for range 2 { // the same acknowledgement again, after its answer was lost
		if err := client.AcknowledgeRun(ctx, started.RunID, ack); err != nil {
			t.Fatalf("acknowledge the create: %v", err)
		}
	}
	if err := client.AcknowledgeRun(ctx, started.RunID, cellapi.RunAcknowledgement{Generation: 1, WorkflowRunUID: "another"}); cellapi.CodeOf(err) != cellapi.CodeRunIntegrity {
		t.Fatalf("an acknowledgement of another WorkflowRun = %v, want %s", err, cellapi.CodeRunIntegrity)
	}

	admission := cellapi.RunAdmission{JobUID: wfrJob, PodUID: "pod-a"}
	if _, err := other.AdmitRunPod(ctx, started.RunID, admission); cellapi.CodeOf(err) != cellapi.CodeRunNotFound {
		t.Fatalf("cell-1 asked the gate for cell-0's run: %v, want %s", err, cellapi.CodeRunNotFound)
	}
	if run := f.get(t, started.RunID); run.State != ports.WorkflowRunPending || run.JobUID != "" {
		t.Fatalf("cell-1's admission left the run %s bound to %q", run.State, run.JobUID)
	}
	if ok, err := client.AdmitRunPod(ctx, started.RunID, admission); err != nil || !ok {
		t.Fatalf("the gate = %v, %v; want the pod admitted", ok, err)
	}
	if ok, err := client.AdmitRunPod(ctx, started.RunID, cellapi.RunAdmission{JobUID: "job-other", PodUID: "pod-b"}); err != nil || ok {
		t.Fatalf("the gate for another Job = %v, %v; want refused", ok, err)
	}
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunRunning, "the admitted pod")

	if _, err := f.runs.Cancel(asTenant(wfrTenant), wfrTenant, started.RunID); err != nil {
		t.Fatal(err)
	}
	stop := dueRun(t, client, started.RunID)
	if stop.Generation != cellapi.RunGenerationStop || stop.BoundJobUID != wfrJob {
		t.Fatalf("the stop = generation %d bound to %q, want generation 2 bound to %s", stop.Generation, stop.BoundJobUID, wfrJob)
	}
	if open := openRuns(t, client); len(open) != 1 || open[0] != (cellapi.OpenRun{RunID: started.RunID, Generation: 2, AckedGeneration: 1, BoundJobUID: wfrJob, DeadlineSlotMillis: 10000}) {
		t.Fatalf("the open runs = %+v, want the run with its stop not acknowledged", open)
	}
	if open := openRuns(t, other); len(open) != 0 {
		t.Fatalf("cell-1's open runs = %+v, want none", open)
	}
	stopped := cellapi.RunReport{
		Generation: cellapi.RunGenerationStop, ReportID: uuid.NewString(), WorkflowRunUID: wrUID(started.RunID),
		PersistedJobUID: wfrJob, JobCondition: cellapi.JobConditionNone,
		Pods: []cellapi.RunPod{{UID: "pod-a", JobUID: wfrJob, Outcome: cellapi.PodOutcomeFailed}},
	}
	if got, err := client.ReportRun(ctx, started.RunID, stopped); err != nil || got != cellapi.OutcomeRunAhead {
		t.Fatalf("the stop's report before its acknowledgement = %q, %v; want ahead", got, err)
	}
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunCancelling, "the ahead report")
	if err := client.AcknowledgeRun(ctx, started.RunID, cellapi.RunAcknowledgement{Generation: cellapi.RunGenerationStop, WorkflowRunUID: wrUID(started.RunID)}); err != nil {
		t.Fatalf("acknowledge the stop: %v", err)
	}
	stopped.ReportID = uuid.NewString()
	if got, err := client.ReportRun(ctx, started.RunID, stopped); err != nil || got != cellapi.OutcomeAccepted {
		t.Fatalf("the stop's report again = %q, %v; want accepted", got, err)
	}
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunCancelled, "the stop's report after its acknowledgement")
	if runs, err := client.RunsDue(ctx, 8); err != nil || len(runs) != 0 {
		t.Fatalf("due runs after the stop's acknowledgement = %+v, %v; want none", runs, err)
	}
	if open := openRuns(t, client); len(open) != 0 {
		t.Fatalf("the open runs after the reservation went back = %+v, want none", open)
	}
	older := stopped
	older.Generation, older.ReportID = cellapi.RunGenerationCreate, uuid.NewString()
	if got, err := client.ReportRun(ctx, started.RunID, older); err != nil || got != cellapi.OutcomeRunStale {
		t.Fatalf("a create report after the stop's = %q, %v; want stale", got, err)
	}
}

// openRuns is every open run of the cell, read a page of one run at a time.
func openRuns(t *testing.T, client *cellapi.Client) []cellapi.OpenRun {
	t.Helper()
	var all []cellapi.OpenRun
	after := ""
	for {
		page, err := client.RunsOpen(context.Background(), after, 1)
		if err != nil {
			t.Fatalf("open runs: %v", err)
		}
		all = append(all, page...)
		if len(page) < 1 {
			return all
		}
		after = page[len(page)-1].RunID
	}
}

// dueRun is the one due run with the ID among the cell's due runs.
func dueRun(t *testing.T, client *cellapi.Client, runID string) cellapi.RunCommand {
	t.Helper()
	runs, err := client.RunsDue(context.Background(), 8)
	if err != nil {
		t.Fatalf("due runs: %v", err)
	}
	for _, r := range runs {
		if r.RunID == runID {
			return r
		}
	}
	t.Fatalf("run %s is not among the due runs %+v", runID, runs)
	return cellapi.RunCommand{}
}
