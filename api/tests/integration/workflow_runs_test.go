// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// Single executions of agentic workflows (migration 000102, phase 6.1 of #1062) against a
// real PostgreSQL, on the roles production uses: loop_runtime_api for the owner's requests
// and loop_runtime_worker for the cells' agents and the results service. The guards are
// the ones formal/runs/WorkflowRun.tla checks: one terminal and one event per run; success
// only from an output of a succeeded pod of the bound Job, with the declared digest;
// nothing decides a cancelling run but the cell's stop; Cancelled only after the cell
// reported nothing running; the output deadline never fails a run that holds an eligible
// output; one next-stage run, written only by success and reading the winner; a new
// attempt only after the previous one ended without success and left the cell.
//
// Concurrency barriers are deterministic: a transaction held open on a known backend, and
// pg_blocking_pids to see the other one wait behind it. Time on the database's clock is
// moved through the superuser connection, which is never a role the functions run as.
const (
	wfrOwner   = "wfr-uid"
	wfrAccount = "acct-wfr"
	wfrTenant  = "tn-wfr-a"
	wfrOther   = "tn-wfr-b"
	wfrCell    = "cell-0"
)

type workflowRunFixture struct {
	request *db.PgxAdapter
	worker  *pgxpool.Pool
	runs    *store.PostgresWorkflowRuns // request role, tenant scoped
	cell    *store.PostgresWorkflowRuns // worker role
	outbox  *store.PostgresDeliveryOutbox
	admin   *pgxpool.Pool
}

func newWorkflowRunFixture(t *testing.T) workflowRunFixture {
	t.Helper()
	admin := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	cleanup := func() {
		ctx := context.Background()
		tx, err := admin.Begin(ctx)
		if err != nil {
			t.Errorf("cleanup: %v", err)
			return
		}
		defer func() { _ = tx.Rollback(ctx) }()
		// The immutable rows refuse a DELETE through their triggers; the fixture's own
		// cleanup is the only writer that skips them.
		for _, q := range []string{
			`SET LOCAL session_replication_role = replica`,
			`DELETE FROM platform_events WHERE tenant_id IN ($1, $2) AND idempotency_key LIKE 'run/%'`,
			`UPDATE workflow_runs SET winner_output_id = NULL WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM workflow_runs WHERE tenant_id IN ($1, $2) AND stage > 1`,
			`DELETE FROM workflow_run_outputs WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM workflow_run_pods WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM workflow_runs WHERE tenant_id IN ($1, $2) AND previous_run_id IS NOT NULL`,
			`DELETE FROM workflow_runs WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM workflow_stages WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM workflows WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_retired_uids WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_retired_records WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_cell_states WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_commands WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_revisions WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_environments WHERE tenant_id IN ($1, $2)`,
		} {
			args := []any{wfrTenant, wfrOther}
			if strings.HasPrefix(q, "SET") {
				args = nil
			}
			if _, err := tx.Exec(ctx, q, args...); err != nil {
				t.Errorf("cleanup %q: %v", q, err)
				return
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Errorf("cleanup commit: %v", err)
		}
	}
	cleanup()
	seed, err := sql.Open("pgx", seedDBURL())
	if err != nil {
		t.Fatalf("open seed DB: %v", err)
	}
	t.Cleanup(func() { _ = seed.Close() })
	projectCapSeed(t, seed, wfrOwner, wfrAccount, wfrTenant, wfrOther, "pro")
	t.Cleanup(func() { cleanup(); projectCapCleanup(t, seed, wfrOwner) })

	request, err := db.NewPool(context.Background(), dsnOrSkip(t, "LOOP_RUNTIME_API_DATABASE_URL"), db.PoolConfig{
		MaxConns: 4, HealthCheckPeriod: time.Minute, MaxConnLifetime: time.Hour, MaxConnIdleTime: time.Hour,
		ConnectTimeout: 10 * time.Second, StatementTimeout: "30000", TenantScoped: true,
	})
	if err != nil {
		t.Fatalf("open request pool: %v", err)
	}
	t.Cleanup(request.Close)
	requireCurrentUser(t, request.Pool, "loop_runtime_api")
	worker := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_WORKER_DATABASE_URL"))
	requireCurrentUser(t, worker, "loop_runtime_worker")
	return workflowRunFixture{
		request: request, worker: worker,
		runs:   &store.PostgresWorkflowRuns{DB: request},
		cell:   &store.PostgresWorkflowRuns{DB: &db.PgxAdapter{Pool: worker}},
		outbox: &store.PostgresDeliveryOutbox{DB: request},
		admin:  admin,
	}
}

// environment registers an environment of the tenant and records one delivery revision
// whose definitions the workflows run.
func (f workflowRunFixture) environment(t *testing.T, tenant, name string) (ports.DeliveryEnvironment, int64) {
	t.Helper()
	ctx := asTenant(tenant)
	env, err := f.outbox.RegisterEnvironment(ctx, tenant, "proj-"+name, name, wfrCell)
	if err != nil {
		t.Fatalf("register environment %s: %v", name, err)
	}
	return env, f.revision(t, tenant, env, ports.DeliveryOperationRunDefinition, "definitions of "+name)
}

func (f workflowRunFixture) revision(t *testing.T, tenant string, env ports.DeliveryEnvironment, kind ports.DeliveryOperationKind, content string) int64 {
	t.Helper()
	ctx := asTenant(tenant)
	tx, err := f.request.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	op := uuid.NewString()
	rev, err := f.outbox.RecordRevision(ctx, &db.PgxTxAdapter{Tx: tx}, ports.DeliveryRevisionRequest{
		TenantID: tenant, EnvironmentUID: env.UID, OperationID: op, OperationKind: kind,
		RequestDigest: store.SnapshotDigest([]byte("request:" + content)), Snapshot: []byte("snapshot:" + content),
	})
	if err != nil {
		t.Fatalf("record revision %q: %v", content, err)
	}
	if err := f.outbox.SettleOperation(ctx, &db.PgxTxAdapter{Tx: tx}, tenant, env.UID, op); err != nil {
		t.Fatalf("settle revision %q: %v", content, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return rev.Revision
}

func startRequest(tenant string, env ports.DeliveryEnvironment, revision int64, operationID, content string, components ...string) ports.StartWorkflowRequest {
	stages := make([]ports.WorkflowStage, len(components))
	for i, c := range components {
		stages[i] = ports.WorkflowStage{Component: c, ActiveDeadline: 10 * time.Minute, Snapshot: []byte("stage " + c + " of " + content)}
	}
	return ports.StartWorkflowRequest{
		TenantID: tenant, EnvironmentUID: env.UID, OperationID: operationID,
		RequestDigest: store.SnapshotDigest([]byte("start:" + content)), Revision: revision, Stages: stages,
		OutputDeadline: 5 * time.Minute, OutputRetention: 24 * time.Hour,
		CPUMillis: 500, MemoryBytes: 256 << 20, MaxOpenWorkflows: 10,
	}
}

func (f workflowRunFixture) start(t *testing.T, in ports.StartWorkflowRequest) ports.StartedRun {
	t.Helper()
	got, err := f.runs.Start(asTenant(in.TenantID), in)
	if err != nil {
		t.Fatalf("start workflow: %v", err)
	}
	return got
}

// The cell's side of a run: the agent acknowledges what it wrote, and reports the facts of
// the WorkflowRun it reads back.
const wfrUID = "wr-0001"

func (f workflowRunFixture) ack(t *testing.T, runID string, generation int) ports.WorkflowRun {
	t.Helper()
	run, err := f.cell.Ack(context.Background(), wfrCell, runID, generation, wfrUID+runID[:8])
	if err != nil {
		t.Fatalf("ack generation %d of run %s: %v", generation, runID, err)
	}
	return run
}

func reportOf(runID string) ports.RunCellReport {
	return ports.RunCellReport{CellID: wfrCell, RunID: runID, WorkflowRunUID: wfrUID + runID[:8], JobCondition: ports.JobConditionNone}
}

func (f workflowRunFixture) report(t *testing.T, r ports.RunCellReport) ports.WorkflowRun {
	t.Helper()
	run, err := f.cell.Report(context.Background(), r)
	if err != nil {
		t.Fatalf("report run %s: %v", r.RunID, err)
	}
	return run
}

func outputOf(runID, job, pod, content string) ports.RunOutput {
	d := store.SnapshotDigest([]byte(content))
	return ports.RunOutput{
		RunID: runID, JobUID: job, PodUID: pod, ObjectKey: "runs/" + runID + "/" + pod, ObjectVersion: "v-" + pod,
		SizeBytes: int64(len(content)), Digest: d, DeclaredSize: int64(len(content)), DeclaredDigest: d,
	}
}

func (f workflowRunFixture) record(t *testing.T, o ports.RunOutput) string {
	t.Helper()
	id, err := f.cell.RecordOutput(context.Background(), o)
	if err != nil {
		t.Fatalf("record output of pod %s: %v", o.PodUID, err)
	}
	return id
}

// running takes a fresh run to Running with Job job.
func (f workflowRunFixture) running(t *testing.T, runID, job string) {
	t.Helper()
	f.ack(t, runID, ports.RunCellCreate)
	r := reportOf(runID)
	r.JobUID = job
	if got := f.report(t, r); got.State != ports.WorkflowRunRunning || got.JobUID != job {
		t.Fatalf("after the Job was bound the run is %s with Job %q, want Running with %s", got.State, got.JobUID, job)
	}
}

// events counts the terminal events of a run.
func (f workflowRunFixture) events(t *testing.T, runID string) map[string]int {
	t.Helper()
	rows, err := f.admin.Query(context.Background(),
		`SELECT event_type FROM platform_events WHERE idempotency_key LIKE 'run/' || $1 || '/%'`, runID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var et string
		if err := rows.Scan(&et); err != nil {
			t.Fatal(err)
		}
		out[et]++
	}
	return out
}

func (f workflowRunFixture) runsOfWorkflow(t *testing.T, workflowID string) []ports.WorkflowRun {
	t.Helper()
	rows, err := f.admin.Query(context.Background(),
		`SELECT run_id::text, tenant_id FROM workflow_runs WHERE workflow_id = $1 ORDER BY stage, attempt`, workflowID)
	if err != nil {
		t.Fatal(err)
	}
	type key struct{ id, tenant string }
	var keys []key
	for rows.Next() {
		var k key
		if err := rows.Scan(&k.id, &k.tenant); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	rows.Close()
	out := make([]ports.WorkflowRun, 0, len(keys))
	for _, k := range keys {
		r, err := f.runs.Get(asTenant(k.tenant), k.tenant, k.id)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func (f workflowRunFixture) reservationReleased(t *testing.T, workflowID string) bool {
	t.Helper()
	var released bool
	if err := f.admin.QueryRow(context.Background(),
		`SELECT reservation_released_at IS NOT NULL FROM workflows WHERE workflow_id = $1`, workflowID).Scan(&released); err != nil {
		t.Fatal(err)
	}
	return released
}

func wantRunErr(t *testing.T, err, want error, what string) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: got %v, want %v", what, err, want)
	}
}

// A two-stage workflow: the first stage's winning output, and nothing else, becomes the
// input of the second stage's run, which only the success writes; each run has one event.
func TestTwoStageWorkflowPassesTheConfirmedOutput(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "chain")
	started := f.start(t, startRequest(wfrTenant, env, rev, uuid.NewString(), "chain", "plan", "act"))

	f.running(t, started.RunID, "job-1")
	r := reportOf(started.RunID)
	r.JobUID, r.JobCondition = "job-1", ports.JobConditionComplete
	r.Pods = []ports.RunPod{{UID: "pod-a", Outcome: ports.PodSucceeded}}
	if got := f.report(t, r); got.State != ports.WorkflowRunAwaitingOutput {
		t.Fatalf("a Complete Job without an output leaves the run %s, want AwaitingOutput", got.State)
	}
	if runs := f.runsOfWorkflow(t, started.WorkflowID); len(runs) != 1 {
		t.Fatalf("before the success the workflow has %d runs, want 1", len(runs))
	}
	winner := f.record(t, outputOf(started.RunID, "job-1", "pod-a", "the plan"))

	runs := f.runsOfWorkflow(t, started.WorkflowID)
	if len(runs) != 2 {
		t.Fatalf("after the success the workflow has %d runs, want 2", len(runs))
	}
	first, second := runs[0], runs[1]
	if first.State != ports.WorkflowRunSucceeded || first.WinnerOutputID != winner || first.CellGeneration != ports.RunCellStop {
		t.Fatalf("the first stage is %s, winner %q, generation %d; want Succeeded, %s, %d",
			first.State, first.WinnerOutputID, first.CellGeneration, winner, ports.RunCellStop)
	}
	if second.Stage != 2 || second.Component != "act" || second.State != ports.WorkflowRunPending || second.InputOutputID != winner {
		t.Fatalf("the second stage is stage %d %q %s with input %q; want stage 2 \"act\" Pending reading %s",
			second.Stage, second.Component, second.State, second.InputOutputID, winner)
	}
	if ev := f.events(t, started.RunID); len(ev) != 1 || ev["run.succeeded"] != 1 {
		t.Fatalf("the first stage's events are %v, want one run.succeeded", ev)
	}

	// The second stage runs to its own success; the workflow then holds nothing more.
	f.running(t, second.RunID, "job-2")
	r = reportOf(second.RunID)
	r.JobUID, r.JobCondition = "job-2", ports.JobConditionComplete
	r.Pods = []ports.RunPod{{UID: "pod-b", Outcome: ports.PodSucceeded}}
	f.report(t, r)
	f.record(t, outputOf(second.RunID, "job-2", "pod-b", "the result"))
	if runs := f.runsOfWorkflow(t, started.WorkflowID); len(runs) != 2 || runs[1].State != ports.WorkflowRunSucceeded {
		t.Fatalf("after the last stage the workflow has %d runs, the last %s; want 2, Succeeded", len(runs), runs[len(runs)-1].State)
	}
	if f.reservationReleased(t, started.WorkflowID) {
		t.Fatal("the reservation was released before the cell reported the runs stopped")
	}
	for _, id := range []string{started.RunID, second.RunID} {
		f.ack(t, id, ports.RunCellStop)
		r := reportOf(id)
		r.StoppedAbsent = true
		f.report(t, r)
	}
	if !f.reservationReleased(t, started.WorkflowID) {
		t.Fatal("the reservation is held after every run was reported stopped with nothing running")
	}
}

// The output of a pod that failed never wins, even when it was recorded first; neither does
// content whose digest differs from what the producer declared, nor a pod of another Job.
func TestOnlyAnIntactOutputOfASucceededPodOfTheBoundJobWins(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "eligible")
	started := f.start(t, startRequest(wfrTenant, env, rev, uuid.NewString(), "eligible", "only"))
	f.running(t, started.RunID, "job-1")

	f.record(t, outputOf(started.RunID, "job-1", "pod-failed", "first, from a pod that failed"))
	corrupt := outputOf(started.RunID, "job-1", "pod-corrupt", "declared")
	corrupt.Digest = store.SnapshotDigest([]byte("what was stored"))
	f.record(t, corrupt)
	f.record(t, outputOf(started.RunID, "job-other", "pod-stray", "from a Job that is not the run's"))

	r := reportOf(started.RunID)
	r.JobUID, r.JobCondition = "job-1", ports.JobConditionComplete
	r.Pods = []ports.RunPod{{UID: "pod-failed", Outcome: ports.PodFailed}, {UID: "pod-corrupt", Outcome: ports.PodSucceeded}, {UID: "pod-good", Outcome: ports.PodSucceeded}}
	if got := f.report(t, r); got.State != ports.WorkflowRunAwaitingOutput {
		t.Fatalf("with no eligible output the run is %s, want AwaitingOutput", got.State)
	}
	good := f.record(t, outputOf(started.RunID, "job-1", "pod-good", "the good one"))
	got, err := f.runs.Get(asTenant(wfrTenant), wfrTenant, started.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != ports.WorkflowRunSucceeded || got.WinnerOutputID != good {
		t.Fatalf("the run is %s with winner %q, want Succeeded with %s", got.State, got.WinnerOutputID, good)
	}
}

// A lost upload response is recovered by recording what the store holds again; another
// object for the same pod or key is an integrity error, and two succeeded producers make
// one terminal and one next stage.
func TestOutputRecordingIsIdempotentAndOneProducerWins(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "producers")
	started := f.start(t, startRequest(wfrTenant, env, rev, uuid.NewString(), "producers", "one", "two"))
	f.running(t, started.RunID, "job-1")
	r := reportOf(started.RunID)
	r.JobUID, r.JobCondition = "job-1", ports.JobConditionComplete
	r.Pods = []ports.RunPod{{UID: "pod-a", Outcome: ports.PodSucceeded}, {UID: "pod-b", Outcome: ports.PodSucceeded}}
	f.report(t, r)

	a := outputOf(started.RunID, "job-1", "pod-a", "from a")
	first := f.record(t, a)
	if again := f.record(t, a); again != first {
		t.Fatalf("recording the same object again gave output %s, want %s", again, first)
	}
	other := a
	other.ObjectVersion = "v-replaced"
	_, err := f.cell.RecordOutput(context.Background(), other)
	wantRunErr(t, err, ports.ErrRunIntegrity, "another version for the same pod")
	f.record(t, outputOf(started.RunID, "job-1", "pod-b", "from b"))

	runs := f.runsOfWorkflow(t, started.WorkflowID)
	if len(runs) != 2 || runs[0].WinnerOutputID != first || runs[1].InputOutputID != first {
		t.Fatalf("got %d runs, winner %q, next input %q; want 2 runs reading %s", len(runs), runs[0].WinnerOutputID, runs[len(runs)-1].InputOutputID, first)
	}
	if ev := f.events(t, started.RunID); ev["run.succeeded"] != 1 || len(ev) != 1 {
		t.Fatalf("events %v, want one run.succeeded", ev)
	}
}

// Cancelling blocks success, failure and upload grants; the run becomes Cancelled only on
// the cell's report of the stop with nothing running, with one event and no next stage.
func TestCancellingBlocksEveryOtherDecision(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "cancel")
	started := f.start(t, startRequest(wfrTenant, env, rev, uuid.NewString(), "cancel", "one", "two"))
	f.running(t, started.RunID, "job-1")
	if ok, err := f.cell.GrantUpload(context.Background(), started.RunID, "job-1", "pod-a"); err != nil || !ok {
		t.Fatalf("a running pod of the bound Job got grant %v, %v; want true", ok, err)
	}

	got, err := f.runs.Cancel(asTenant(wfrTenant), wfrTenant, started.RunID)
	if err != nil || got.State != ports.WorkflowRunCancelling || got.CellGeneration != ports.RunCellStop {
		t.Fatalf("cancel: %v, %s generation %d; want Cancelling, %d", err, got.State, got.CellGeneration, ports.RunCellStop)
	}
	if ok, err := f.cell.GrantUpload(context.Background(), started.RunID, "job-1", "pod-a"); err != nil || ok {
		t.Fatalf("a cancelling run gave a grant: %v, %v", ok, err)
	}
	// The upload that was in flight lands, the Job completes: the run stays Cancelling.
	f.record(t, outputOf(started.RunID, "job-1", "pod-a", "too late"))
	r := reportOf(started.RunID)
	r.JobUID, r.JobCondition = "job-1", ports.JobConditionComplete
	r.Pods = []ports.RunPod{{UID: "pod-a", Outcome: ports.PodSucceeded}}
	if got := f.report(t, r); got.State != ports.WorkflowRunCancelling {
		t.Fatalf("an eligible output decided a cancelling run: %s", got.State)
	}
	stopped := reportOf(started.RunID)
	stopped.StoppedAbsent = true
	_, err = f.cell.Report(context.Background(), stopped)
	wantRunErr(t, err, ports.ErrRunIntegrity, "a stop reported before the agent acknowledged it")

	f.ack(t, started.RunID, ports.RunCellStop)
	if got := f.report(t, stopped); got.State != ports.WorkflowRunCancelled {
		t.Fatalf("after the cell reported the stop the run is %s, want Cancelled", got.State)
	}
	if runs := f.runsOfWorkflow(t, started.WorkflowID); len(runs) != 1 {
		t.Fatalf("a cancelled stage wrote a next stage: %d runs", len(runs))
	}
	if ev := f.events(t, started.RunID); len(ev) != 1 || ev["run.cancelled"] != 1 {
		t.Fatalf("events %v, want one run.cancelled", ev)
	}
	if again, err := f.runs.Cancel(asTenant(wfrTenant), wfrTenant, started.RunID); err != nil || again.State != ports.WorkflowRunCancelled {
		t.Fatalf("cancelling again: %v, %s; want Cancelled unchanged", err, again.State)
	}
}

// Cancellation and success race for the same run in both commit orders: the one that
// commits first decides, the other gets the state it left, and only success writes a next
// stage.
func TestCancellationAndSuccessDisputeOneDecision(t *testing.T) {
	for _, cancelFirst := range []bool{true, false} {
		name := "success commits first"
		if cancelFirst {
			name = "cancellation commits first"
		}
		t.Run(name, func(t *testing.T) {
			f := newWorkflowRunFixture(t)
			env, rev := f.environment(t, wfrTenant, "race")
			started := f.start(t, startRequest(wfrTenant, env, rev, uuid.NewString(), "race", "one", "two"))
			f.running(t, started.RunID, "job-1")
			r := reportOf(started.RunID)
			r.JobUID, r.JobCondition = "job-1", ports.JobConditionComplete
			r.Pods = []ports.RunPod{{UID: "pod-a", Outcome: ports.PodSucceeded}}
			f.report(t, r)
			o := outputOf(started.RunID, "job-1", "pod-a", "raced")

			if cancelFirst {
				tx, pid := beginTenantTx(t, f, wfrTenant)
				if _, err := generated.New().CancelWorkflowRun(asTenant(wfrTenant), tx, generated.CancelWorkflowRunParams{TenantID: wfrTenant, RunID: pgUUID(t, started.RunID)}); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { _, err := f.cell.RecordOutput(context.Background(), o); done <- err }()
				waitAnyBlockedBehind(t, f.admin, pid, nil)
				if err := tx.Commit(context.Background()); err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil {
					t.Fatalf("the output recorded behind the cancellation: %v", err)
				}
			} else {
				tx, pid := beginWorkerTx(t, f)
				if _, err := generated.New().RecordWorkflowRunOutput(context.Background(), tx, generated.RecordWorkflowRunOutputParams{
					RunID: pgUUID(t, started.RunID), JobUid: o.JobUID, PodUid: o.PodUID, ObjectKey: o.ObjectKey, ObjectVersion: o.ObjectVersion,
					SizeBytes: o.SizeBytes, Digest: o.Digest, DeclaredSize: o.DeclaredSize, DeclaredDigest: o.DeclaredDigest,
				}); err != nil {
					t.Fatal(err)
				}
				done := make(chan ports.WorkflowRun, 1)
				go func() {
					got, err := f.runs.Cancel(asTenant(wfrTenant), wfrTenant, started.RunID)
					if err != nil {
						t.Errorf("cancel behind the success: %v", err)
					}
					done <- got
				}()
				waitAnyBlockedBehind(t, f.admin, pid, nil)
				if err := tx.Commit(context.Background()); err != nil {
					t.Fatal(err)
				}
				if got := <-done; got.State != ports.WorkflowRunSucceeded {
					t.Fatalf("the cancellation behind a committed success left %s, want Succeeded", got.State)
				}
			}

			runs := f.runsOfWorkflow(t, started.WorkflowID)
			want := ports.WorkflowRunSucceeded
			if cancelFirst {
				want = ports.WorkflowRunCancelling
			}
			if runs[0].State != want {
				t.Fatalf("the run is %s, want %s", runs[0].State, want)
			}
			if cancelFirst != (len(runs) == 1) {
				t.Fatalf("%d runs after %s", len(runs), name)
			}
			terminal := 0
			for _, n := range f.events(t, started.RunID) {
				terminal += n
			}
			if want := map[bool]int{true: 0, false: 1}[cancelFirst]; terminal != want {
				t.Fatalf("%d terminal events, want %d", terminal, want)
			}
		})
	}
}

// A Job gone without a terminal the cell could prove leaves the run Unknown: no new Job,
// no decision. A late report of the Job's completion moves it on; otherwise only an
// explicit resolution ends it.
func TestLostJobIsHeldUnknownUntilEvidenceOrResolution(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "lost")

	late := f.start(t, startRequest(wfrTenant, env, rev, uuid.NewString(), "lost-late", "one"))
	f.running(t, late.RunID, "job-1")
	r := reportOf(late.RunID)
	r.JobUID, r.JobAbsent = "job-1", true
	if got := f.report(t, r); got.State != ports.WorkflowRunUnknown || got.UnknownReason != "JobLost" {
		t.Fatalf("a Job gone without a terminal left the run %s (%s), want Unknown (JobLost)", got.State, got.UnknownReason)
	}
	// A report that still sees the Job, older than the absence, changes nothing.
	r.JobAbsent = false
	if got := f.report(t, r); got.State != ports.WorkflowRunUnknown || !got.JobAbsent {
		t.Fatalf("a stale report brought the Job back: %s, absent %v", got.State, got.JobAbsent)
	}
	r.JobCondition, r.Pods = ports.JobConditionComplete, []ports.RunPod{{UID: "pod-a", Outcome: ports.PodSucceeded}}
	if got := f.report(t, r); got.State != ports.WorkflowRunAwaitingOutput {
		t.Fatalf("the late report of the completion left the run %s, want AwaitingOutput", got.State)
	}

	resolved := f.start(t, startRequest(wfrTenant, env, rev, uuid.NewString(), "lost-resolved", "one"))
	f.running(t, resolved.RunID, "job-9")
	r = reportOf(resolved.RunID)
	r.JobUID, r.JobAbsent = "job-9", true
	f.report(t, r)
	got, err := f.runs.Resolve(asTenant(wfrTenant), wfrTenant, resolved.RunID)
	if err != nil || got.State != ports.WorkflowRunFailed || got.FailureReason != "Resolved" {
		t.Fatalf("resolve: %v, %s (%s); want Failed (Resolved)", err, got.State, got.FailureReason)
	}
	if again, err := f.runs.Resolve(asTenant(wfrTenant), wfrTenant, resolved.RunID); err != nil || again.State != ports.WorkflowRunFailed {
		t.Fatalf("resolving again: %v, %s", err, again.State)
	}
	_, err = f.runs.Resolve(asTenant(wfrTenant), wfrTenant, late.RunID)
	wantRunErr(t, err, ports.ErrRunTransitionNotAllowed, "resolve a run that is not Unknown")
	if ev := f.events(t, resolved.RunID); len(ev) != 1 || ev["run.failed"] != 1 {
		t.Fatalf("events %v, want one run.failed", ev)
	}
}

// A report that contradicts a recorded fact is an integrity error and changes nothing; a
// report of another cell does not reach the run.
func TestReportsThatContradictRecordedFactsAreRefused(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "facts")
	started := f.start(t, startRequest(wfrTenant, env, rev, uuid.NewString(), "facts", "one"))
	f.running(t, started.RunID, "job-1")
	r := reportOf(started.RunID)
	r.JobUID, r.JobCondition = "job-1", ports.JobConditionFailed
	r.Pods = []ports.RunPod{{UID: "pod-a", Outcome: ports.PodFailed}}
	if got := f.report(t, r); got.State != ports.WorkflowRunFailed || got.FailureReason != "JobFailed" {
		t.Fatalf("a Failed Job left the run %s (%s), want Failed (JobFailed)", got.State, got.FailureReason)
	}

	for name, mutate := range map[string]func(*ports.RunCellReport){
		"another Job":         func(r *ports.RunCellReport) { r.JobUID = "job-2" },
		"a flipped condition": func(r *ports.RunCellReport) { r.JobCondition = ports.JobConditionComplete },
		"a flipped pod":       func(r *ports.RunCellReport) { r.Pods = []ports.RunPod{{UID: "pod-a", Outcome: ports.PodSucceeded}} },
		"another WorkflowRun": func(r *ports.RunCellReport) { r.WorkflowRunUID = "wr-other" },
	} {
		bad := r
		mutate(&bad)
		_, err := f.cell.Report(context.Background(), bad)
		wantRunErr(t, err, ports.ErrRunIntegrity, name)
	}
	other := r
	other.CellID = "cell-1"
	_, err := f.cell.Report(context.Background(), other)
	wantRunErr(t, err, ports.ErrRunNotFound, "a report from another cell")
	_, err = f.cell.Ack(context.Background(), wfrCell, started.RunID, ports.RunCellCreate, "wr-other")
	wantRunErr(t, err, ports.ErrRunIntegrity, "an acknowledgement with another WorkflowRun")
	if ev := f.events(t, started.RunID); len(ev) != 1 || ev["run.failed"] != 1 {
		t.Fatalf("events %v, want one run.failed", ev)
	}
}

// The output deadline counts only while the cell's reports keep arriving, never fails a run
// that holds an eligible output, and fails a run without one once, with one event.
func TestOutputDeadlineCountsObservedTimeOnly(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "deadline")
	started := f.start(t, startRequest(wfrTenant, env, rev, uuid.NewString(), "deadline", "one"))
	f.running(t, started.RunID, "job-1")
	r := reportOf(started.RunID)
	r.JobUID, r.JobCondition = "job-1", ports.JobConditionComplete
	r.Pods = []ports.RunPod{{UID: "pod-a", Outcome: ports.PodSucceeded}}
	f.report(t, r)

	// An hour without the cell's reports, nor the API to count, adds nothing.
	f.shift(t, started.RunID, `output_wait_ticked_at = clock_timestamp() - interval '1 hour', last_reported_at = clock_timestamp() - interval '1 hour'`)
	got, err := f.cell.TickOutputDeadline(context.Background(), started.RunID, time.Minute)
	if err != nil || got.State != ports.WorkflowRunAwaitingOutput || f.waited(t, started.RunID) != 0 {
		t.Fatalf("an unobserved hour: %v, %s, waited %d ms; want AwaitingOutput, 0", err, got.State, f.waited(t, started.RunID))
	}
	// Observed time counts, one step at most per tick: the five minute deadline needs five.
	for i := 0; i < 4; i++ {
		f.shift(t, started.RunID, `output_wait_ticked_at = clock_timestamp() - interval '10 minutes', last_reported_at = clock_timestamp()`)
		if got, err := f.cell.TickOutputDeadline(context.Background(), started.RunID, time.Minute); err != nil || got.State != ports.WorkflowRunAwaitingOutput {
			t.Fatalf("tick %d: %v, %s", i+1, err, got.State)
		}
	}
	if w := f.waited(t, started.RunID); w != 4*60_000 {
		t.Fatalf("four observed ticks counted %d ms, want %d", w, 4*60_000)
	}
	f.shift(t, started.RunID, `output_wait_ticked_at = clock_timestamp() - interval '10 minutes', last_reported_at = clock_timestamp()`)
	got, err = f.cell.TickOutputDeadline(context.Background(), started.RunID, time.Minute)
	if err != nil || got.State != ports.WorkflowRunFailed || got.FailureReason != "OutputDeadline" {
		t.Fatalf("the fifth observed minute: %v, %s (%s); want Failed (OutputDeadline)", err, got.State, got.FailureReason)
	}
	if again, err := f.cell.TickOutputDeadline(context.Background(), started.RunID, time.Minute); err != nil || again.State != ports.WorkflowRunFailed {
		t.Fatalf("a tick after the terminal: %v, %s", err, again.State)
	}
	if ev := f.events(t, started.RunID); len(ev) != 1 || ev["run.failed"] != 1 {
		t.Fatalf("events %v, want one run.failed", ev)
	}

	// An output confirmed while the run awaits it, one millisecond before the deadline, wins
	// at the tick that would have failed the run: the tick decides before it counts.
	edge := f.start(t, startRequest(wfrTenant, env, rev, uuid.NewString(), "deadline-edge", "one"))
	f.running(t, edge.RunID, "job-3")
	r = reportOf(edge.RunID)
	r.JobUID, r.JobCondition = "job-3", ports.JobConditionComplete
	r.Pods = []ports.RunPod{{UID: "pod-c", Outcome: ports.PodSucceeded}}
	f.report(t, r)
	f.shift(t, edge.RunID, `output_wait_ms = 299999, output_wait_ticked_at = clock_timestamp() - interval '10 minutes', last_reported_at = clock_timestamp()`)
	confirmed := f.record(t, outputOf(edge.RunID, "job-3", "pod-c", "at the edge"))
	got, err = f.cell.TickOutputDeadline(context.Background(), edge.RunID, time.Minute)
	if err != nil || got.State != ports.WorkflowRunSucceeded || got.WinnerOutputID != confirmed {
		t.Fatalf("the tick after a confirmed output: %v, %s (%s) winner %q; want Succeeded with %s", err, got.State, got.FailureReason, got.WinnerOutputID, confirmed)
	}

	// A run that holds an eligible output when the deadline is due succeeds.
	held := f.start(t, startRequest(wfrTenant, env, rev, uuid.NewString(), "deadline-held", "one"))
	f.running(t, held.RunID, "job-2")
	f.record(t, outputOf(held.RunID, "job-2", "pod-b", "in time"))
	r = reportOf(held.RunID)
	r.JobUID, r.JobCondition = "job-2", ports.JobConditionComplete
	r.Pods = []ports.RunPod{{UID: "pod-b", Outcome: ports.PodSucceeded}}
	if got := f.report(t, r); got.State != ports.WorkflowRunSucceeded {
		t.Fatalf("a run with an eligible output is %s, want Succeeded", got.State)
	}
}

func (f workflowRunFixture) shift(t *testing.T, runID, set string) {
	t.Helper()
	if _, err := f.admin.Exec(context.Background(), `UPDATE workflow_runs SET `+set+` WHERE run_id = $1`, runID); err != nil {
		t.Fatal(err)
	}
}

func (f workflowRunFixture) waited(t *testing.T, runID string) int64 {
	t.Helper()
	var ms int64
	if err := f.admin.QueryRow(context.Background(), `SELECT output_wait_ms FROM workflow_runs WHERE run_id = $1`, runID).Scan(&ms); err != nil {
		t.Fatal(err)
	}
	return ms
}

// A new attempt starts only after the previous one ended as Failed or Cancelled and the cell
// reported it stopped with nothing running; it never reuses the previous run, and a replay
// returns it.
func TestRetryNeedsAnEndedAttemptThatLeftTheCell(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "retry")
	started := f.start(t, startRequest(wfrTenant, env, rev, uuid.NewString(), "retry", "one"))
	retry := ports.RetryRunRequest{
		TenantID: wfrTenant, PreviousRunID: started.RunID, OperationID: uuid.NewString(),
		RequestDigest: store.SnapshotDigest([]byte("retry")), CPUMillis: 500, MemoryBytes: 256 << 20, MaxOpenWorkflows: 10,
	}
	f.running(t, started.RunID, "job-1")
	_, err := f.runs.Retry(asTenant(wfrTenant), retry)
	wantRunErr(t, err, ports.ErrRunRetryNotAllowed, "retry a running run")

	r := reportOf(started.RunID)
	r.JobUID, r.JobCondition = "job-1", ports.JobConditionFailed
	f.report(t, r)
	_, err = f.runs.Retry(asTenant(wfrTenant), retry)
	wantRunErr(t, err, ports.ErrRunRetryNotAllowed, "retry before the cell reported the stop")

	f.ack(t, started.RunID, ports.RunCellStop)
	stopped := reportOf(started.RunID)
	stopped.StoppedAbsent = true
	f.report(t, stopped)
	if !f.reservationReleased(t, started.WorkflowID) {
		t.Fatal("the ended workflow holds its reservation after the stop")
	}
	next, err := f.runs.Retry(asTenant(wfrTenant), retry)
	if err != nil || next.Replayed || next.RunID == started.RunID || next.WorkflowID != started.WorkflowID {
		t.Fatalf("retry: %v, %+v", err, next)
	}
	if f.reservationReleased(t, started.WorkflowID) {
		t.Fatal("the retried workflow does not hold its reservation again")
	}
	if replay, err := f.runs.Retry(asTenant(wfrTenant), retry); err != nil || !replay.Replayed || replay.RunID != next.RunID {
		t.Fatalf("replay: %v, %+v; want run %s replayed", err, replay, next.RunID)
	}
	second := retry
	second.OperationID = uuid.NewString()
	_, err = f.runs.Retry(asTenant(wfrTenant), second)
	wantRunErr(t, err, ports.ErrRunRetryNotAllowed, "a second retry of the same attempt")
	run, err := f.runs.Get(asTenant(wfrTenant), wfrTenant, next.RunID)
	if err != nil || run.Attempt != 2 || run.PreviousRunID != started.RunID || run.JobUID != "" {
		t.Fatalf("the retry is %+v, %v; want attempt 2 of %s with no Job", run, err, started.RunID)
	}
}

// Replaying a start returns the original identities; the same operation with another
// request is refused, and a plan's limit on open workflows holds under concurrent starts.
func TestRunRequestReplayReturnsOriginalIdentity(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "replay")
	op := uuid.NewString()
	in := startRequest(wfrTenant, env, rev, op, "replay", "one")
	first := f.start(t, in)
	again := f.start(t, in)
	if !again.Replayed || again.RunID != first.RunID || again.WorkflowID != first.WorkflowID {
		t.Fatalf("replay gave %+v, want %+v replayed", again, first)
	}
	other := startRequest(wfrTenant, env, rev, op, "another request", "one")
	_, err := f.runs.Start(asTenant(wfrTenant), other)
	wantRunErr(t, err, ports.ErrRunRequestConflict, "the same operation with another request")
	if runs := f.runsOfWorkflow(t, first.WorkflowID); len(runs) != 1 {
		t.Fatalf("%d runs after the replays, want 1", len(runs))
	}
}

func TestOpenWorkflowLimitHoldsUnderConcurrentStarts(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "limit")
	in := startRequest(wfrTenant, env, rev, uuid.NewString(), "limit-1", "one")
	in.MaxOpenWorkflows = 1

	tx, pid := beginTenantTx(t, f, wfrTenant)
	if _, err := (&store.PostgresWorkflowRuns{DB: &db.PgxTxAdapter{Tx: tx}}).Start(asTenant(wfrTenant), in); err != nil {
		t.Fatal(err)
	}
	second := startRequest(wfrTenant, env, rev, uuid.NewString(), "limit-2", "one")
	second.MaxOpenWorkflows = 1
	done := make(chan error, 1)
	go func() { _, err := f.runs.Start(asTenant(wfrTenant), second); done <- err }()
	waitAnyBlockedBehind(t, f.admin, pid, nil)
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantRunErr(t, <-done, ports.ErrRunConcurrencyLimit, "a second start behind the first under a limit of one")
	// The other tenant has its own count.
	otherEnv, otherRev := f.environment(t, wfrOther, "limit-other")
	o := startRequest(wfrOther, otherEnv, otherRev, uuid.NewString(), "limit-other", "one")
	o.MaxOpenWorkflows = 1
	f.start(t, o)
}

// A delivery operation neither starts, repeats nor ends a run: two runs keep their
// identities and states across a deploy and a rollback of their environment, and a
// revision that only carries definitions starts nothing.
func TestDeliveryOperationsLeaveRunsAlone(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "independent")
	if n := f.count(t, `SELECT count(*) FROM workflow_runs WHERE environment_uid = $1`, env.UID); n != 0 {
		t.Fatalf("a revision of run definitions started %d runs", n)
	}
	a := f.start(t, startRequest(wfrTenant, env, rev, uuid.NewString(), "independent-a", "one"))
	b := f.start(t, startRequest(wfrTenant, env, rev, uuid.NewString(), "independent-b", "one"))
	f.running(t, a.RunID, "job-a")
	f.revision(t, wfrTenant, env, ports.DeliveryOperationDeploy, "a deploy during the runs")
	f.revision(t, wfrTenant, env, ports.DeliveryOperationRollback, "a rollback during the runs")
	ra, _ := f.runs.Get(asTenant(wfrTenant), wfrTenant, a.RunID)
	rb, _ := f.runs.Get(asTenant(wfrTenant), wfrTenant, b.RunID)
	if ra.State != ports.WorkflowRunRunning || ra.JobUID != "job-a" || rb.State != ports.WorkflowRunPending {
		t.Fatalf("after the deploy and the rollback: %s with Job %q, %s; want Running with job-a, Pending", ra.State, ra.JobUID, rb.State)
	}
	if n := f.count(t, `SELECT count(*) FROM workflow_runs WHERE environment_uid = $1`, env.UID); n != 2 {
		t.Fatalf("%d runs after the delivery operations, want 2", n)
	}
}

func (f workflowRunFixture) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := f.admin.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The roles reach the runs only through their own functions, and a tenant never reaches
// another tenant's run.
func TestRunFunctionsAreBoundToTheirRolesAndTenants(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "roles")
	started := f.start(t, startRequest(wfrTenant, env, rev, uuid.NewString(), "roles", "one"))

	_, err := f.runs.Cancel(asTenant(wfrOther), wfrOther, started.RunID)
	wantRunErr(t, err, ports.ErrRunNotFound, "another tenant's cancel")
	_, err = f.runs.Get(asTenant(wfrOther), wfrOther, started.RunID)
	if err == nil {
		t.Fatal("another tenant read the run")
	}
	// The request role cannot report for a cell, nor write the tables.
	asRequest := &store.PostgresWorkflowRuns{DB: f.request}
	_, err = asRequest.Ack(asTenant(wfrTenant), wfrCell, started.RunID, ports.RunCellCreate, "wr-x")
	requirePermissionDenied(t, err, "the request role acknowledging for a cell")
	_, err = f.request.Pool.Exec(asTenant(wfrTenant), `UPDATE workflow_runs SET state = 'Succeeded' WHERE run_id = $1`, started.RunID)
	requirePermissionDenied(t, err, "the request role writing workflow_runs")
	// The worker cannot start a workflow, nor write the tables.
	_, err = f.cell.Start(context.Background(), startRequest(wfrTenant, env, rev, uuid.NewString(), "roles-worker", "one"))
	requirePermissionDenied(t, err, "the worker starting a workflow")
	_, err = f.worker.Exec(context.Background(), `DELETE FROM workflow_runs WHERE run_id = $1`, started.RunID)
	requirePermissionDenied(t, err, "the worker deleting a run")
}

func requirePermissionDenied(t *testing.T, err error, what string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("%s: got %v, want permission denied", what, err)
	}
}

func beginTenantTx(t *testing.T, f workflowRunFixture, tenant string) (pgx.Tx, int32) {
	t.Helper()
	ctx := asTenant(tenant)
	tx, err := f.request.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	var pid int32
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	return tx, pid
}

func beginWorkerTx(t *testing.T, f workflowRunFixture) (pgx.Tx, int32) {
	t.Helper()
	tx, err := f.worker.BeginTx(context.Background(), pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	var pid int32
	// The backend PID is read with no row locked, so the run function still runs alone.
	if err := tx.QueryRow(context.Background(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	return tx, pid
}
