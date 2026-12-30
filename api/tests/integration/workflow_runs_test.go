// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// Single executions of agentic workflows (migrations 000108 to 000112, phase 6.1 of #1062)
// against a real PostgreSQL, on the roles production uses: loop_runtime_api for the owner's
// requests and loop_runtime_worker for the cells' agents, the start gate and the results
// service. Each test names the guard of formal/runs (WorkflowRun.tla, RunDeadline.tla,
// RunCommands.tla) it holds, and fails when that guard is taken out of the migrations.
//
// The superuser connection only cleans the fixture, moves an environment's placement, and
// writes rows by a path the functions never take, to show that a later check holds on its
// own. Time is the database's: the deadline tests wait for its slots to pass.
const (
	wfrOwner   = "wfr-uid"
	wfrAccount = "acct-wfr"
	wfrTenant  = "tn-wfr-a"
	wfrOther   = "tn-wfr-b"
	wfrCell    = "cell-0"
	wfrJob     = "job-1"
)

type workflowRunFixture struct {
	request *db.PgxAdapter
	worker  *pgxpool.Pool
	runs    *store.PostgresWorkflowRuns // request role, tenant scoped
	cell    *store.PostgresWorkflowRuns // worker role
	outbox  *store.PostgresDeliveryOutbox
	admin   *pgxpool.Pool
	// slotWork is how long the work of each slot takes past its reports, before its probe:
	// the time a loaded host can take (#1961).
	slotWork time.Duration
	clock    *deadlineClock
}

// deadlineClock is the time the fixture holds the deadline's clock at (public.workflow_clock,
// 000125), from its first nextSlot to its cleanup; zero until then.
type deadlineClock struct {
	at       time.Time
	original string // pg_get_functiondef of the migration's workflow_clock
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
		// The immutable rows refuse a DELETE through their triggers, and replica mode also
		// skips the foreign keys between them; the fixture's cleanup is the only writer that
		// does this.
		for _, q := range []string{
			`SET LOCAL session_replication_role = replica`,
			`DELETE FROM platform_events WHERE tenant_id IN ($1, $2) AND idempotency_key LIKE 'run/%'`,
			`DELETE FROM platform_events WHERE tenant_id IN ($1, $2) AND idempotency_key LIKE 'delivery/%'`,
			`DELETE FROM workflow_run_reports_used WHERE run_id IN (SELECT run_id FROM workflow_runs WHERE tenant_id IN ($1, $2))`,
			`DELETE FROM workflow_run_report_arrivals WHERE run_id IN (SELECT run_id FROM workflow_runs WHERE tenant_id IN ($1, $2))`,
			`DELETE FROM workflow_run_outputs WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM workflow_run_intents WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM workflow_run_pods WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM workflow_runs WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM workflow_stages WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM workflows WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_certification_requests WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_deletion_cells WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_deletions WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_operations WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM delivery_retired_uids WHERE tenant_id IN ($1, $2)`,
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
		MaxConns: 8, HealthCheckPeriod: time.Minute, MaxConnLifetime: time.Hour, MaxConnIdleTime: time.Hour,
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
		clock:  &deadlineClock{},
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
	tx, err := f.request.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	op := uuid.NewString()
	rev, err := f.outbox.RecordRevision(ctx, &db.PgxTxAdapter{Tx: tx}, ports.DeliveryRevisionRequest{
		TenantID: tenant, EnvironmentUID: env.UID, OperationID: op, OperationKind: ports.DeliveryOperationRunDefinition,
		RequestDigest: store.SnapshotDigest([]byte("request:" + name)), Snapshot: snapshotOf("definitions of " + name),
	})
	if err != nil {
		t.Fatalf("record revision of %s: %v", name, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// The worker settles, alone in its transaction: the request role settles nothing (000113).
	settle, err := f.worker.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = settle.Rollback(context.Background()) }()
	worker := &store.PostgresDeliveryOutbox{DB: &db.PgxAdapter{Pool: f.worker}}
	if err := worker.SettleOperation(ctx, &db.PgxTxAdapter{Tx: settle}, tenant, env.UID, op); err != nil {
		t.Fatalf("settle revision of %s: %v", name, err)
	}
	if err := settle.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return env, rev.Revision
}

func startRequest(tenant string, env ports.DeliveryEnvironment, revision int64, content string, components ...string) ports.StartWorkflowRequest {
	stages := make([]ports.WorkflowStage, len(components))
	for i, c := range components {
		stages[i] = ports.WorkflowStage{
			Component: c, ActiveDeadline: 10 * time.Minute, CPUMillis: 500, MemoryBytes: 256 << 20,
			Snapshot: []byte("stage " + c + " of " + content),
		}
	}
	return ports.StartWorkflowRequest{
		TenantID: tenant, EnvironmentUID: env.UID, OperationID: uuid.NewString(),
		RequestDigest: store.SnapshotDigest([]byte("start:" + content)), Revision: revision, Stages: stages,
		OutputDeadline: 5 * time.Minute, DeadlineSlot: 10 * time.Second, OutputRetention: 24 * time.Hour,
		MaxOpenWorkflows: 10,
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

// startOne starts a one-stage workflow in a new environment.
func (f workflowRunFixture) startOne(t *testing.T, name string) ports.StartedRun {
	t.Helper()
	env, rev := f.environment(t, wfrTenant, name)
	return f.start(t, startRequest(wfrTenant, env, rev, name, "agent"))
}

func (f workflowRunFixture) get(t *testing.T, runID string) ports.WorkflowRun {
	t.Helper()
	run, err := f.cell.GetAcrossTenants(context.Background(), runID)
	if err != nil {
		t.Fatalf("read run %s: %v", runID, err)
	}
	return run
}

func wrUID(runID string) string { return "wr-" + runID[:8] }

func (f workflowRunFixture) ack(t *testing.T, runID string, generation int) {
	t.Helper()
	if _, err := f.cell.Ack(context.Background(), wfrCell, runID, generation, wrUID(runID)); err != nil {
		t.Fatalf("ack generation %d of run %s: %v", generation, runID, err)
	}
}

// reportOf is a report of generation g that sees the run's WorkflowRun, with Job wfrJob
// persisted and at the run's name, and nothing ended yet.
func reportOf(runID string, g int) ports.RunCellReport {
	return ports.RunCellReport{
		CellID: wfrCell, RunID: runID, Generation: g, ReportID: uuid.NewString(), StampSlot: 0,
		WorkflowRunUID: wrUID(runID), PersistedJobUID: wfrJob, JobAtName: wfrJob, JobCondition: ports.JobConditionNone,
	}
}

func complete(r ports.RunCellReport, pods ...ports.RunPodReport) ports.RunCellReport {
	r.JobCondition, r.ConditionOf, r.Pods = ports.JobConditionComplete, r.PersistedJobUID, pods
	return r
}

func succeeded(pod string) ports.RunPodReport {
	return ports.RunPodReport{UID: pod, JobUID: wfrJob, Outcome: ports.PodSucceeded}
}

func (f workflowRunFixture) report(t *testing.T, r ports.RunCellReport) ports.RunReportOutcome {
	t.Helper()
	got, err := f.cell.Report(context.Background(), r)
	if err != nil {
		t.Fatalf("report run %s: %v", r.RunID, err)
	}
	return got
}

func (f workflowRunFixture) admit(t *testing.T, runID, job, pod string) bool {
	t.Helper()
	ok, err := f.cell.Admit(context.Background(), runID, job, pod)
	if err != nil {
		t.Fatalf("admit pod %s of Job %s: %v", pod, job, err)
	}
	return ok
}

func (f workflowRunFixture) grant(t *testing.T, runID, pod string) bool {
	t.Helper()
	ok, err := f.cell.GrantUpload(context.Background(), runID, wfrJob, pod)
	if err != nil {
		t.Fatalf("grant pod %s: %v", pod, err)
	}
	return ok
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

// running takes a fresh run to Running with Job wfrJob, and admits the pods.
func (f workflowRunFixture) running(t *testing.T, runID string, pods ...string) {
	t.Helper()
	f.ack(t, runID, ports.RunCellCreate)
	f.report(t, reportOf(runID, ports.RunCellCreate))
	for _, p := range pods {
		if !f.admit(t, runID, wfrJob, p) {
			t.Fatalf("the gate refused pod %s of the bound Job", p)
		}
	}
	if got := f.get(t, runID); got.State != ports.WorkflowRunRunning || got.JobUID != wfrJob {
		t.Fatalf("the run is %s with Job %q, want Running with %s", got.State, got.JobUID, wfrJob)
	}
}

// granted takes a run to Running with the pods admitted and an upload intent each.
func (f workflowRunFixture) granted(t *testing.T, runID string, pods ...string) {
	t.Helper()
	f.running(t, runID, pods...)
	for _, p := range pods {
		if !f.grant(t, runID, p) {
			t.Fatalf("the results service may not authorize admitted pod %s of a Running run", p)
		}
	}
}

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
		`SELECT run_id::text FROM workflow_runs WHERE workflow_id = $1 ORDER BY stage, attempt`, workflowID)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	out := make([]ports.WorkflowRun, 0, len(ids))
	for _, id := range ids {
		out = append(out, f.get(t, id))
	}
	return out
}

func wantState(t *testing.T, run ports.WorkflowRun, want ports.WorkflowRunState, why string) {
	t.Helper()
	if run.State != want {
		t.Fatalf("%s: the run is %s (%s%s), want %s", why, run.State, run.UnknownReason, run.FailureReason, want)
	}
}

func wantRunErr(t *testing.T, err, want error, what string) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: got %v, want %v", what, err, want)
	}
}

// stopped acknowledges the stop and reports the run's name empty with the pods' outcomes.
func (f workflowRunFixture) stopped(t *testing.T, runID string, pods ...ports.RunPodReport) {
	t.Helper()
	f.ack(t, runID, ports.RunCellStop)
	r := reportOf(runID, ports.RunCellStop)
	r.JobAtName, r.Pods = "", pods
	if got := f.report(t, r); got != ports.RunReportAccepted {
		t.Fatalf("the report of the stop was %s, want accepted", got)
	}
}

// A two-stage workflow: the first stage's winning output, and nothing else, becomes the
// input of the second stage's run, which only the success writes (SuccessorFromWinner); each
// run has one event (OneTerminalEvent), and the capacity goes back only after the stop.
func TestTwoStageWorkflowPassesTheConfirmedOutput(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "chain")
	started := f.start(t, startRequest(wfrTenant, env, rev, "chain", "plan", "act"))

	f.granted(t, started.RunID, "pod-a")
	f.report(t, complete(reportOf(started.RunID, 1)))
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunAwaitingOutput, "a Complete Job without an output")
	if runs := f.runsOfWorkflow(t, started.WorkflowID); len(runs) != 1 {
		t.Fatalf("before the success the workflow has %d runs, want 1", len(runs))
	}
	winner := f.record(t, outputOf(started.RunID, wfrJob, "pod-a", "the plan"))
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunAwaitingOutput, "an output whose producer's outcome is not known")
	f.report(t, complete(reportOf(started.RunID, 1), succeeded("pod-a")))

	runs := f.runsOfWorkflow(t, started.WorkflowID)
	if len(runs) != 2 {
		t.Fatalf("after the success the workflow has %d runs, want 2", len(runs))
	}
	first, second := runs[0], runs[1]
	wantState(t, first, ports.WorkflowRunSucceeded, "the first stage")
	if first.WinnerOutputID != winner || first.CellGeneration != ports.RunCellStop || first.ReservationReleased {
		t.Fatalf("the first stage has winner %q, generation %d, released %v; want %s, %d, false",
			first.WinnerOutputID, first.CellGeneration, first.ReservationReleased, winner, ports.RunCellStop)
	}
	if second.Stage != 2 || second.Component != "act" || second.InputOutputID != winner || second.State != ports.WorkflowRunPending {
		t.Fatalf("the second stage is stage %d %q reading %q in %s; want stage 2 \"act\" reading %s, Pending",
			second.Stage, second.Component, second.InputOutputID, second.State, winner)
	}
	if ev := f.events(t, first.RunID); len(ev) != 1 || ev["run.succeeded"] != 1 {
		t.Fatalf("the first stage's events are %v, want one run.succeeded", ev)
	}
	due, err := f.cell.DueInCell(context.Background(), wfrCell, 100)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, d := range due {
		if d.RunID == second.RunID {
			found = true
			if d.InputObjectKey != "runs/"+first.RunID+"/pod-a" || d.Generation != ports.RunCellCreate {
				t.Fatalf("the second stage is due with input %q, generation %d", d.InputObjectKey, d.Generation)
			}
		}
	}
	if !found {
		t.Fatal("the second stage's run is not due in its cell")
	}
	f.stopped(t, first.RunID, succeeded("pod-a"))
	if !f.get(t, first.RunID).ReservationReleased {
		t.Fatal("the first stage still holds its capacity after the cell reported it stopped")
	}
}

// A request is one per identity: the same operation and digest get the same run back, and
// another digest is refused (OneRunPerIdentity, DigestChecked).
func TestStartReplaysTheSameRequestAndRefusesAnother(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "replay")
	in := startRequest(wfrTenant, env, rev, "replay", "agent")
	first := f.start(t, in)
	again := f.start(t, in)
	if !again.Replayed || again.RunID != first.RunID || first.Replayed {
		t.Fatalf("the replay got %+v after %+v, want the same run replayed", again, first)
	}
	other := in
	other.RequestDigest = store.SnapshotDigest([]byte("another request"))
	_, err := f.runs.Start(asTenant(wfrTenant), other)
	wantRunErr(t, err, ports.ErrRunRequestConflict, "the same operation with another digest")
}

// Two requests with one identity at once: the second waits for the first one's lock, reads
// again under it, and gets the first one's run back instead of inserting (ReplayRecheck).
func TestConcurrentStartReadsAgainUnderTheLock(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "race")
	in := startRequest(wfrTenant, env, rev, "race", "agent")
	ctx := asTenant(wfrTenant)

	tx, err := f.request.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	holder := &store.PostgresWorkflowRuns{DB: &db.PgxTxAdapter{Tx: tx}}
	first, err := holder.Start(ctx, in)
	if err != nil {
		t.Fatalf("the first request: %v", err)
	}
	var (
		second    ports.StartedRun
		secondErr error
		done      = make(chan struct{})
	)
	go func() {
		defer close(done)
		second, secondErr = f.runs.Start(ctx, in)
	}()
	waitForLockWaiter(t, f.admin)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if secondErr != nil {
		t.Fatalf("the second request, after the first one committed: %v", secondErr)
	}
	if !second.Replayed || second.RunID != first.RunID {
		t.Fatalf("the second request got %+v, want the first one's run %s replayed", second, first.RunID)
	}
}

// waitForLockWaiter waits until some backend waits on an advisory lock.
func waitForLockWaiter(t *testing.T, admin *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := admin.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no request waited on the advisory lock")
}

// A request behind a lock of its identity held by slow work gets ErrRunBusy within its
// budget (two seconds of lock_timeout) instead of waiting for the holder, and the lock covers
// only the re-read and the write: a request with another identity is not held.
func TestStartBehindAHeldLockIsBusyWithinItsBudget(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "busy")
	in := startRequest(wfrTenant, env, rev, "busy", "agent")
	ctx := context.Background()

	tx, err := f.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	key := "workflow-request/" + env.UID + "/" + in.OperationID + "/" + in.Stages[0].Component
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key); err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	_, err = f.runs.Start(asTenant(wfrTenant), in)
	took := time.Since(begin)
	wantRunErr(t, err, ports.ErrRunBusy, "a start behind a held lock")
	if took > 3*time.Second {
		t.Fatalf("the busy answer took %s, past the two-second budget and a second of slack", took)
	}

	other := startRequest(wfrTenant, env, rev, "busy-other", "agent")
	begin = time.Now()
	if _, err := f.runs.Start(asTenant(wfrTenant), other); err != nil {
		t.Fatalf("a start with another identity: %v", err)
	}
	if took := time.Since(begin); took > time.Second {
		t.Fatalf("a start with another identity took %s behind someone else's lock", took)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.start(t, in); got.Replayed {
		t.Fatal("the busy request had recorded something")
	}
}

// The start gate admits a pod of a Pending run and binds its Job, and then only pods of that
// Job (StartGate, GateChecksJob); a refused pod is not recorded.
func TestGateAdmitsOnlyTheBoundJob(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "gate")
	f.ack(t, started.RunID, ports.RunCellCreate)
	if !f.admit(t, started.RunID, wfrJob, "pod-a") {
		t.Fatal("the gate refused the first pod of a Pending run")
	}
	run := f.get(t, started.RunID)
	wantState(t, run, ports.WorkflowRunRunning, "after the gate admitted the first pod")
	if run.JobUID != wfrJob {
		t.Fatalf("the gate bound Job %q, want %s", run.JobUID, wfrJob)
	}
	if f.admit(t, started.RunID, "job-2", "pod-b") {
		t.Fatal("the gate admitted a pod of another Job into a Running run")
	}
	if !f.admit(t, started.RunID, wfrJob, "pod-c") || !f.admit(t, started.RunID, wfrJob, "pod-a") {
		t.Fatal("the gate refused a pod of the bound Job, or the same pod asking again")
	}
	if f.grant(t, started.RunID, "pod-b") {
		t.Fatal("the results service may authorize a pod the gate refused")
	}
	ended := reportOf(started.RunID, 1)
	ended.Pods = []ports.RunPodReport{{UID: "pod-c", JobUID: wfrJob, Outcome: ports.PodFailed}}
	f.report(t, ended)
	if f.grant(t, started.RunID, "pod-c") {
		t.Fatal("the results service may authorize a pod whose outcome is known (GrantNeedsAdmitted)")
	}
	r := reportOf(started.RunID, 1)
	r.PersistedJobUID = "job-2"
	_, err := f.cell.Report(context.Background(), r)
	wantRunErr(t, err, ports.ErrRunIntegrity, "a WorkflowRun that persisted another Job than the gate bound")
}

// The success checks the bound Job on its own (SuccessNeedsBound): a pod and its output
// recorded for another Job, by a path that skips the gate and the grant, never win, while
// the bound Job is Complete and the output is intact.
func TestSuccessNeedsTheBoundJob(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "bound")
	f.running(t, started.RunID, "pod-a")
	f.report(t, complete(reportOf(started.RunID, 1), succeeded("pod-a")))
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunAwaitingOutput, "a Complete Job")

	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO workflow_run_pods (run_id, pod_uid, tenant_id, job_uid, state, ended_at)
		 VALUES ($1, 'pod-x', $2, 'job-x', 'succeeded', clock_timestamp())`,
		`INSERT INTO workflow_run_intents (run_id, pod_uid, tenant_id) VALUES ($1, 'pod-x', $2)`,
	} {
		if _, err := f.admin.Exec(ctx, q, started.RunID, wfrTenant); err != nil {
			t.Fatal(err)
		}
	}
	f.record(t, outputOf(started.RunID, "job-x", "pod-x", "a foreign output"))
	f.report(t, complete(reportOf(started.RunID, 1), succeeded("pod-a")))
	run := f.get(t, started.RunID)
	wantState(t, run, ports.WorkflowRunAwaitingOutput, "an intact output of another Job")
	if run.WinnerOutputID != "" {
		t.Fatalf("an output of another Job won: %s", run.WinnerOutputID)
	}
}

// The first output recorded that can still win goes first (SuccessFirstRecorded): an output
// recorded earlier whose producer has not ended holds the later one back, and wins once its
// producer succeeded.
func TestFirstRecordedOutputWins(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "first")
	f.granted(t, started.RunID, "pod-a", "pod-b")
	f.report(t, complete(reportOf(started.RunID, 1)))
	early := f.record(t, outputOf(started.RunID, wfrJob, "pod-a", "early"))
	f.record(t, outputOf(started.RunID, wfrJob, "pod-b", "late"))
	f.report(t, complete(reportOf(started.RunID, 1), succeeded("pod-b")))
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunAwaitingOutput, "a later output while the earlier producer runs")
	f.report(t, complete(reportOf(started.RunID, 1), succeeded("pod-a"), succeeded("pod-b")))
	run := f.get(t, started.RunID)
	wantState(t, run, ports.WorkflowRunSucceeded, "once the earlier producer succeeded")
	if run.WinnerOutputID != early {
		t.Fatalf("the winner is %s, want the first recorded %s", run.WinnerOutputID, early)
	}
}

// An output wins only with the declared content (SuccessNeedsIntact), from a producer the
// cell reported succeeded (SuccessNeedsPod), once the Job is Complete (SuccessNeedsComplete).
func TestSuccessNeedsIntactOutputOfASucceededProducerAndAComplete(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "eligible")
	f.granted(t, started.RunID, "pod-a", "pod-b", "pod-c")
	bad := outputOf(started.RunID, wfrJob, "pod-a", "what was written")
	bad.DeclaredDigest = store.SnapshotDigest([]byte("what was declared"))
	f.record(t, bad)
	f.record(t, outputOf(started.RunID, wfrJob, "pod-b", "good"))
	r := reportOf(started.RunID, 1)
	r.Pods = []ports.RunPodReport{succeeded("pod-a"), succeeded("pod-b")}
	f.report(t, r)
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunRunning, "outputs before the Job is Complete")
	f.record(t, outputOf(started.RunID, wfrJob, "pod-c", "of a failed pod"))
	f.report(t, complete(reportOf(started.RunID, 1), succeeded("pod-a"), succeeded("pod-b"),
		ports.RunPodReport{UID: "pod-c", JobUID: wfrJob, Outcome: ports.PodFailed}))
	run := f.get(t, started.RunID)
	wantState(t, run, ports.WorkflowRunSucceeded, "an intact output of a succeeded producer")
	var winnerPod string
	if err := f.admin.QueryRow(context.Background(), `SELECT pod_uid FROM workflow_run_outputs WHERE output_id = $1`,
		run.WinnerOutputID).Scan(&winnerPod); err != nil {
		t.Fatal(err)
	}
	if winnerPod != "pod-b" {
		t.Fatalf("the winner is the output of %s, want pod-b's", winnerPod)
	}
}

// Cancelling blocks every decision but its confirmation (CancelBlocksSuccess,
// CancelBlocksJobFail, CancelBlocksGrant), and Cancelled needs the stop acknowledged, no Job
// at the run's name and every admitted pod's outcome (CancelNeedsStop, CancelNeedsNoJob,
// CancelNeedsOutcomes).
func TestCancellingBlocksDecisionsUntilTheCellReportsTheStop(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "cancel")
	f.granted(t, started.RunID, "pod-a", "pod-b")
	f.record(t, outputOf(started.RunID, wfrJob, "pod-a", "an output"))
	run, err := f.runs.Cancel(asTenant(wfrTenant), wfrTenant, started.RunID)
	if err != nil {
		t.Fatal(err)
	}
	wantState(t, run, ports.WorkflowRunCancelling, "a cancelled run")
	if run.CellGeneration != ports.RunCellStop {
		t.Fatalf("a cancelled run asks the cell for generation %d, want the stop", run.CellGeneration)
	}
	f.report(t, complete(reportOf(started.RunID, 1), succeeded("pod-a")))
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunCancelling, "a provable success after the cancel")
	if f.grant(t, started.RunID, "pod-b") {
		t.Fatal("the results service may renew an authorization after the cancel")
	}

	failing := f.startOne(t, "cancel-fail")
	f.running(t, failing.RunID)
	if _, err := f.runs.Cancel(asTenant(wfrTenant), wfrTenant, failing.RunID); err != nil {
		t.Fatal(err)
	}
	fr := reportOf(failing.RunID, 1)
	fr.JobCondition, fr.ConditionOf = ports.JobConditionFailed, wfrJob
	f.report(t, fr)
	wantState(t, f.get(t, failing.RunID), ports.WorkflowRunCancelling, "a Failed Job after the cancel")

	f.ack(t, started.RunID, ports.RunCellStop)
	r := reportOf(started.RunID, ports.RunCellStop)
	r.Pods = []ports.RunPodReport{{UID: "pod-b", JobUID: wfrJob, Outcome: ports.PodFailed}}
	f.report(t, r)
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunCancelling, "every outcome with a Job still at the run's name")

	pending := f.startOne(t, "cancel-pods")
	f.running(t, pending.RunID, "pod-a")
	if _, err := f.runs.Cancel(asTenant(wfrTenant), wfrTenant, pending.RunID); err != nil {
		t.Fatal(err)
	}
	f.stopped(t, pending.RunID)
	wantState(t, f.get(t, pending.RunID), ports.WorkflowRunCancelling, "the name empty with an admitted pod without its outcome")

	f.stopped(t, started.RunID)
	run = f.get(t, started.RunID)
	wantState(t, run, ports.WorkflowRunCancelled, "the stop with every outcome")
	if !run.ReservationReleased {
		t.Fatal("a cancelled run still holds its capacity")
	}
	if ev := f.events(t, started.RunID); len(ev) != 1 || ev["run.cancelled"] != 1 {
		t.Fatalf("the events are %v, want one run.cancelled", ev)
	}
}

// Cancelled needs the stop acknowledged (CancelNeedsStop): a report of the stop generation
// that arrives before its acknowledgement is answered ahead and leaves no state
// (AheadReReported); the same facts reported again after the acknowledgement decide.
func TestReportAheadOfItsAcknowledgementLeavesNoState(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "ahead")
	f.running(t, started.RunID)
	if _, err := f.runs.Cancel(asTenant(wfrTenant), wfrTenant, started.RunID); err != nil {
		t.Fatal(err)
	}
	r := reportOf(started.RunID, ports.RunCellStop)
	r.JobAtName = ""
	got := f.report(t, r)
	// The state first: what CancelNeedsStop holds, apart from how the report was answered.
	if run := f.get(t, started.RunID); run.State != ports.WorkflowRunCancelling {
		t.Fatalf("a report of an unacknowledged stop left the run %s, want Cancelling", run.State)
	}
	if got != ports.RunReportAhead {
		t.Fatalf("a report of an unacknowledged stop was %s, want ahead", got)
	}
	if run := f.get(t, started.RunID); run.NameEmpty {
		t.Fatal("the ahead report left the run's name empty")
	}
	f.ack(t, started.RunID, ports.RunCellStop)
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunCancelling, "the acknowledgement alone")
	r.ReportID = uuid.NewString()
	if got := f.report(t, r); got != ports.RunReportAccepted {
		t.Fatalf("the report again after the acknowledgement was %s, want accepted", got)
	}
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunCancelled, "the report again after the acknowledgement")
}

// A report of an older generation than an accepted one is ignored (StaleIgnored): a create
// report that arrives after the stop's report records nothing.
func TestStaleReportIsIgnored(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "stale")
	f.running(t, started.RunID, "pod-a")
	if _, err := f.runs.Cancel(asTenant(wfrTenant), wfrTenant, started.RunID); err != nil {
		t.Fatal(err)
	}
	f.ack(t, started.RunID, ports.RunCellStop)
	f.report(t, reportOf(started.RunID, ports.RunCellStop))
	old := complete(reportOf(started.RunID, ports.RunCellCreate), succeeded("pod-a"))
	if got := f.report(t, old); got != ports.RunReportStale {
		t.Fatalf("a create report after the stop's report was %s, want stale", got)
	}
	if run := f.get(t, started.RunID); run.JobCondition != ports.JobConditionNone {
		t.Fatalf("the stale report recorded the condition %s", run.JobCondition)
	}
}

// A Job gone without a terminal condition holds the run as Unknown (Lost), with the stop
// written; a later report of its Complete, read from the WorkflowRun's status, moves it on
// (ObserveComplete). The owner may resolve an Unknown run only once nothing can still prove a
// success: the condition can no longer be read (ResolveCond), every admitted pod's outcome is
// known (ResolveOutcomes) and every upload intent is resolved (ResolveIntents). Each run below
// misses exactly one of the three.
func TestLostJobHoldsTheRunUnknownUntilNothingCanProveASuccess(t *testing.T) {
	f := newWorkflowRunFixture(t)
	ctx := context.Background()
	failed := func(pod string) ports.RunPodReport {
		return ports.RunPodReport{UID: pod, JobUID: wfrJob, Outcome: ports.PodFailed}
	}
	gone := func(runID string, conditionLost bool, pods ...ports.RunPodReport) ports.RunCellReport {
		r := reportOf(runID, 1)
		r.JobAtName, r.ConditionLost, r.Pods = "", conditionLost, pods
		return r
	}
	resolve := func(runID string) (ports.WorkflowRun, error) {
		return f.runs.Resolve(asTenant(wfrTenant), wfrTenant, runID)
	}

	readable := f.startOne(t, "lost-readable")
	f.granted(t, readable.RunID, "pod-a")
	f.report(t, gone(readable.RunID, false, failed("pod-a")))
	run := f.get(t, readable.RunID)
	wantState(t, run, ports.WorkflowRunUnknown, "a Job gone without a condition")
	if run.UnknownReason != "JobLost" || run.CellGeneration != ports.RunCellStop {
		t.Fatalf("the run is Unknown for %q at generation %d, want JobLost and the stop", run.UnknownReason, run.CellGeneration)
	}
	if err := f.cell.Seal(ctx, readable.RunID, "pod-a"); err != nil {
		t.Fatalf("seal the key of a failed producer: %v", err)
	}
	_, err := resolve(readable.RunID)
	wantRunErr(t, err, ports.ErrRunTransitionNotAllowed, "a resolution while the condition may still be read")
	f.report(t, complete(reportOf(readable.RunID, 1), failed("pod-a")))
	wantState(t, f.get(t, readable.RunID), ports.WorkflowRunAwaitingOutput, "the Complete read from the WorkflowRun's status")

	running := f.startOne(t, "lost-running")
	f.granted(t, running.RunID, "pod-a")
	if !f.admit(t, running.RunID, wfrJob, "pod-b") {
		t.Fatal("the gate refused a pod of the bound Job")
	}
	f.report(t, gone(running.RunID, true, failed("pod-a")))
	if err := f.cell.Seal(ctx, running.RunID, "pod-a"); err != nil {
		t.Fatalf("seal the key of a failed producer: %v", err)
	}
	_, err = resolve(running.RunID)
	wantRunErr(t, err, ports.ErrRunTransitionNotAllowed, "a resolution with an admitted pod still running")
	f.report(t, gone(running.RunID, true, failed("pod-a"), failed("pod-b")))
	if _, err := resolve(running.RunID); err != nil {
		t.Fatalf("a resolution once every outcome is known: %v", err)
	}

	open := f.startOne(t, "lost-open")
	f.granted(t, open.RunID, "pod-a")
	f.report(t, gone(open.RunID, true, failed("pod-a")))
	_, err = resolve(open.RunID)
	wantRunErr(t, err, ports.ErrRunTransitionNotAllowed, "a resolution with an open upload intent")
	if err := f.cell.Seal(ctx, open.RunID, "pod-a"); err != nil {
		t.Fatalf("seal the key of a failed producer: %v", err)
	}
	resolved, err := resolve(open.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.State != ports.WorkflowRunFailed || resolved.FailureReason != "Resolved" {
		t.Fatalf("the resolution left the run %s (%s), want Failed (Resolved)", resolved.State, resolved.FailureReason)
	}
	if again, err := resolve(open.RunID); err != nil || again.State != ports.WorkflowRunFailed {
		t.Fatalf("resolving again got %s, %v", again.State, err)
	}
	if ev := f.events(t, open.RunID); len(ev) != 1 || ev["run.failed"] != 1 {
		t.Fatalf("the events are %v, want one run.failed", ev)
	}
}

// A Failed Job fails the run (FailJob), with one event.
func TestFailedJobFailsTheRun(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "fail")
	f.running(t, started.RunID, "pod-a")
	r := reportOf(started.RunID, 1)
	r.JobCondition, r.ConditionOf = ports.JobConditionFailed, wfrJob
	f.report(t, r)
	run := f.get(t, started.RunID)
	if run.State != ports.WorkflowRunFailed || run.FailureReason != "JobFailed" {
		t.Fatalf("the run is %s (%s), want Failed (JobFailed)", run.State, run.FailureReason)
	}
	r.JobCondition = ports.JobConditionComplete
	r.ReportID = uuid.NewString()
	_, err := f.cell.Report(context.Background(), r)
	wantRunErr(t, err, ports.ErrRunIntegrity, "a Job condition that flipped")
}

// A new attempt starts only after the previous one failed or was cancelled
// (RetryAfterTerminal) and gave its capacity back (RetryAfterRelease), in the same placement,
// compared by cell and epoch (PlacementEpoch).
func TestRetryNeedsAnEndedReleasedAttemptInTheSamePlacement(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "retry")
	started := f.start(t, startRequest(wfrTenant, env, rev, "retry", "agent"))
	retry := func() (ports.StartedRun, error) {
		return f.runs.Retry(asTenant(wfrTenant), ports.RetryRunRequest{
			TenantID: wfrTenant, PreviousRunID: started.RunID, OperationID: "6f7c6c1e-0000-4000-8000-" + started.RunID[24:],
			RequestDigest: store.SnapshotDigest([]byte("retry")), MaxOpenWorkflows: 10,
		})
	}
	f.running(t, started.RunID, "pod-a")
	_, err := retry()
	wantRunErr(t, err, ports.ErrRunRetryNotAllowed, "a retry of a Running attempt")
	r := reportOf(started.RunID, 1)
	r.JobCondition, r.ConditionOf = ports.JobConditionFailed, wfrJob
	f.report(t, r)
	_, err = retry()
	wantRunErr(t, err, ports.ErrRunRetryNotAllowed, "a retry of an attempt that still holds its capacity")
	f.stopped(t, started.RunID, ports.RunPodReport{UID: "pod-a", JobUID: wfrJob, Outcome: ports.PodFailed})

	ctx := context.Background()
	if _, err := f.admin.Exec(ctx, `UPDATE delivery_environments SET placement_epoch = placement_epoch + 1
		WHERE environment_uid = $1`, env.UID); err != nil {
		t.Fatal(err)
	}
	_, err = retry()
	wantRunErr(t, err, ports.ErrRunPlacementMoved, "a retry after the placement moved and came back to the same cell")
	if _, err := f.admin.Exec(ctx, `UPDATE workflow_runs SET placement_epoch = placement_epoch + 1
		WHERE run_id = $1`, started.RunID); err == nil {
		t.Fatal("a run's placement changed")
	}

	other := f.start(t, startRequest(wfrTenant, env, rev, "retry-here", "agent"))
	f.running(t, other.RunID)
	if _, err := f.runs.Cancel(asTenant(wfrTenant), wfrTenant, other.RunID); err != nil {
		t.Fatal(err)
	}
	f.stopped(t, other.RunID)
	req := ports.RetryRunRequest{
		TenantID: wfrTenant, PreviousRunID: other.RunID, OperationID: uuid.NewString(),
		RequestDigest: store.SnapshotDigest([]byte("retry here")), MaxOpenWorkflows: 10,
	}
	second, err := f.runs.Retry(asTenant(wfrTenant), req)
	if err != nil {
		t.Fatalf("a retry of a cancelled, released attempt: %v", err)
	}
	again, err := f.runs.Retry(asTenant(wfrTenant), req)
	if err != nil || !again.Replayed || again.RunID != second.RunID {
		t.Fatalf("the retry replayed got %+v, %v; want run %s replayed", again, err, second.RunID)
	}
	run := f.get(t, second.RunID)
	if run.Attempt != 2 || run.PreviousRunID != other.RunID || run.JobUID != "" {
		t.Fatalf("the new attempt is %d after %q with Job %q", run.Attempt, run.PreviousRunID, run.JobUID)
	}
}

// The key of a producer that succeeded is sealed only once its run can no longer use it
// (SealWaitsDeadline); the key of one that failed may be sealed at once. The collection keeps
// the winner (KeepWinner) and replaces only outputs of an ended run.
func TestSealAndCollectionKeepWhatCanStillWin(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "seal")
	f.granted(t, started.RunID, "pod-a", "pod-b", "pod-c")
	f.report(t, complete(reportOf(started.RunID, 1), succeeded("pod-a"),
		ports.RunPodReport{UID: "pod-b", JobUID: wfrJob, Outcome: ports.PodFailed}))
	ctx := context.Background()
	if ok, err := f.cell.MaySeal(ctx, started.RunID, "pod-a"); err != nil || ok {
		t.Fatalf("may seal the key of a succeeded producer while its run awaits the output: %v, %v", ok, err)
	}
	if ok, err := f.cell.MaySeal(ctx, started.RunID, "pod-b"); err != nil || !ok {
		t.Fatalf("may not seal the key of a failed producer: %v, %v", ok, err)
	}
	if err := f.cell.Seal(ctx, started.RunID, "pod-a"); !errors.Is(err, ports.ErrRunTransitionNotAllowed) {
		t.Fatalf("sealing the key of a succeeded producer while it may win: %v", err)
	}
	loser := f.record(t, outputOf(started.RunID, wfrJob, "pod-c", "late"))
	if ok, err := f.cell.CollectOutput(ctx, loser); err != nil || ok {
		t.Fatalf("collected an output of a run that has not ended: %v, %v", ok, err)
	}
	winner := f.record(t, outputOf(started.RunID, wfrJob, "pod-a", "winner"))
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunAwaitingOutput, "an earlier output whose producer runs")
	f.report(t, complete(reportOf(started.RunID, 1), succeeded("pod-a"), succeeded("pod-c"),
		ports.RunPodReport{UID: "pod-b", JobUID: wfrJob, Outcome: ports.PodFailed}))
	run := f.get(t, started.RunID)
	wantState(t, run, ports.WorkflowRunSucceeded, "the earlier output's producer succeeded")
	if run.WinnerOutputID != loser {
		t.Fatalf("the winner is %s, want the first recorded %s", run.WinnerOutputID, loser)
	}
	if ok, err := f.cell.CollectOutput(ctx, loser); err != nil || ok {
		t.Fatalf("collected the winner: %v, %v", ok, err)
	}
	if ok, err := f.cell.CollectOutput(ctx, winner); err != nil || !ok {
		t.Fatalf("may not collect a losing output of an ended run: %v, %v", ok, err)
	}
}

// deadlineRun is a one-stage workflow whose output deadline is one counted slot of one
// second, Running with the pods admitted and an upload intent each.
func (f workflowRunFixture) deadlineRun(t *testing.T, name string, pods ...string) string {
	t.Helper()
	env, rev := f.environment(t, wfrTenant, name)
	in := startRequest(wfrTenant, env, rev, name, "agent")
	in.OutputDeadline, in.DeadlineSlot = time.Second, time.Second
	started := f.start(t, in)
	f.granted(t, started.RunID, pods...)
	return started.RunID
}

// nextSlot moves the deadline's clock to the next one-second slot, 50 ms into it, and
// returns it. The clock then stays there until the next call, however long the slot's work
// takes. The first call holds the clock past the database's time and every probe recorded
// before, as probes are global, and the test's cleanup gives the clock back.
func (f workflowRunFixture) nextSlot(t *testing.T) int64 {
	t.Helper()
	ctx := context.Background()
	if f.clock.at.IsZero() {
		if err := f.admin.QueryRow(ctx, `SELECT pg_get_functiondef('public.workflow_clock()'::regprocedure)`).Scan(&f.clock.original); err != nil {
			t.Fatalf("read the deadline's clock: %v", err)
		}
		if err := f.admin.QueryRow(ctx, `SELECT GREATEST(clock_timestamp(), (SELECT max(probed_at) FROM workflow_results_probes))`).Scan(&f.clock.at); err != nil {
			t.Fatalf("read the database's time: %v", err)
		}
		t.Cleanup(func() {
			if _, err := f.admin.Exec(context.Background(), f.clock.original); err != nil {
				t.Errorf("give the deadline's clock back: %v", err)
			}
		})
	}
	next := f.clock.at.UnixMilli()/1000 + 1
	f.clock.at = time.UnixMilli(next*1000 + 50).UTC()
	q := fmt.Sprintf(`CREATE OR REPLACE FUNCTION public.workflow_clock() RETURNS timestamptz LANGUAGE sql VOLATILE
		SET search_path = pg_catalog, pg_temp AS $$ SELECT '%s'::timestamptz $$`, f.clock.at.Format("2006-01-02 15:04:05.000000Z07:00"))
	if _, err := f.admin.Exec(ctx, q); err != nil {
		t.Fatalf("hold the deadline's clock at %s: %v", f.clock.at, err)
	}
	return next
}

func (f workflowRunFixture) probe(t *testing.T) {
	t.Helper()
	if err := f.cell.Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (f workflowRunFixture) tick(t *testing.T, runID string) ports.WorkflowRun {
	t.Helper()
	run, err := f.cell.TickDeadline(context.Background(), runID)
	if err != nil {
		t.Fatalf("count the deadline of run %s: %v", runID, err)
	}
	return run
}

// driveSlots runs three slots of the deadline's clock over the runs. In slot S each run gets
// the report complete(S) and becomes AwaitingOutput; in slot A each gets the report second
// returns, if any; a probe completes in both. In slot B the evaluation of A decides, and the
// runs are returned as it left them. With a deadline of one counted slot, a fresh report in
// A expires it: S is the reference, A counts.
func (f workflowRunFixture) driveSlots(t *testing.T, runIDs []string, complete func(i int, s int64) ports.RunCellReport,
	second func(i int, a int64, first ports.RunCellReport) *ports.RunCellReport) []ports.WorkflowRun {
	t.Helper()
	return f.driveSlotsWith(t, runIDs, complete, second, func(int) bool { return true }, true)
}

// driveSlotsWith is driveSlots where evaluate says which runs are evaluated in slot A, and
// probeInA whether the results service's probe completes in it.
func (f workflowRunFixture) driveSlotsWith(t *testing.T, runIDs []string, complete func(i int, s int64) ports.RunCellReport,
	second func(i int, a int64, first ports.RunCellReport) *ports.RunCellReport, evaluate func(i int) bool,
	probeInA bool) []ports.WorkflowRun {
	t.Helper()
	firsts := make([]ports.RunCellReport, len(runIDs))
	s := f.nextSlot(t)
	for i, id := range runIDs {
		firsts[i] = complete(i, s)
		f.report(t, firsts[i])
		wantState(t, f.get(t, id), ports.WorkflowRunAwaitingOutput, "a Complete Job")
	}
	f.probe(t)
	a := f.nextSlot(t)
	for i, id := range runIDs {
		if evaluate(i) {
			f.tick(t, id)
		}
		if r := second(i, a, firsts[i]); r != nil {
			f.report(t, *r)
		}
	}
	time.Sleep(f.slotWork)
	if probeInA {
		f.probe(t)
	}
	f.nextSlot(t)
	out := make([]ports.WorkflowRun, len(runIDs))
	for i, id := range runIDs {
		out[i] = f.tick(t, id)
	}
	return out
}

// The deadline's slots are those of its clock, not of how long the test takes in them: a
// slot whose work takes longer than the slot still holds its report and its probe, and a
// fresh report in it expires a deadline of one counted slot.
func TestOutputDeadlineCountsASlotWhoseWorkIsSlow(t *testing.T) {
	f := newWorkflowRunFixture(t)
	f.slotWork = 1100 * time.Millisecond
	ids := []string{f.deadlineRun(t, "deadline-slow")}
	runs := f.driveSlots(t, ids,
		func(i int, s int64) ports.RunCellReport { return completeAt(ids[i], s) },
		func(i int, a int64, _ ports.RunCellReport) *ports.RunCellReport {
			r := completeAt(ids[i], a)
			return &r
		})
	if !runs[0].DeadlineExpired || runs[0].State != ports.WorkflowRunFailed {
		t.Fatalf("a slot whose work took %s left the run %s, expired %v; want Failed, expired",
			f.slotWork, runs[0].State, runs[0].DeadlineExpired)
	}
}

func completeAt(runID string, slot int64, pods ...ports.RunPodReport) ports.RunCellReport {
	r := complete(reportOf(runID, 1), pods...)
	r.StampSlot = slot
	return r
}

// The output deadline counts a slot only when it and the slot before had a fresh report of
// the cell and a probe of the results service (RunDeadline.tla). Each case runs the same
// slots and only the report in the second slot differs: the control expires and fails, and
// each other case must not count.
func TestOutputDeadlineCountsOnlyObservedSlots(t *testing.T) {
	f := newWorkflowRunFixture(t)
	cases := []string{
		"control",
		"gap",                   // GapResets: no report in the slot; the next pair is a reference again
		"old-stamp",             // FreshCheck: a report made three slots before it arrived
		"future-stamp",          // FreshCheck: a report stamped a slot after the one it arrived in
		"same-stamp",            // OneReportPerSlot: another report stamped like the first slot's
		"same-report",           // ReportOnce: the first slot's report delivered again
		"same-report-new-stamp", // ReportOnce: the first slot's report ID again, stamped in the slot it arrives in
	}
	ids := make([]string, len(cases))
	for i, c := range cases {
		ids[i] = f.deadlineRun(t, "deadline-"+c)
	}
	runs := f.driveSlotsWith(t, ids,
		func(i int, s int64) ports.RunCellReport { return completeAt(ids[i], s) },
		func(i int, a int64, first ports.RunCellReport) *ports.RunCellReport {
			r := completeAt(ids[i], a)
			switch cases[i] {
			case "gap":
				return nil
			case "old-stamp":
				r.StampSlot = a - 3
			case "future-stamp":
				r.StampSlot = a + 1
			case "same-stamp":
				r.StampSlot = first.StampSlot
			case "same-report":
				r = first
			case "same-report-new-stamp":
				r.ReportID = first.ReportID
			}
			return &r
		},
		func(int) bool { return true }, true)
	for i, c := range cases {
		want := ports.WorkflowRunAwaitingOutput
		if c == "control" {
			want = ports.WorkflowRunFailed
		}
		if runs[i].State != want {
			t.Errorf("%s: the run is %s with %d slots counted, want %s", c, runs[i].State, runs[i].DeadlineCredit, want)
		}
	}
	if runs[0].FailureReason != "OutputDeadline" {
		t.Errorf("the control failed for %q, want OutputDeadline", runs[0].FailureReason)
	}
	if ev := f.events(t, ids[0]); len(ev) != 1 || ev["run.failed"] != 1 {
		t.Errorf("the control's events are %v, want one run.failed", ev)
	}
}

// The deadline decides only what its guards allow: never while an upload intent is open
// (DeadlineIntents), and never fails a run whose producer that held an intent was fenced
// before its outcome: it holds the run as Unknown instead (DeadlinePods, EvidenceLost).
func TestOutputDeadlineWaitsForIntentsAndKeepsLostEvidenceUnknown(t *testing.T) {
	f := newWorkflowRunFixture(t)
	open := f.deadlineRun(t, "deadline-open", "pod-a")
	lost := f.deadlineRun(t, "deadline-lost", "pod-a")
	ids := []string{open, lost}
	outcome := []ports.PodOutcome{ports.PodFailed, ports.PodLost}
	runs := f.driveSlots(t, ids,
		func(i int, s int64) ports.RunCellReport {
			return completeAt(ids[i], s, ports.RunPodReport{UID: "pod-a", JobUID: wfrJob, Outcome: outcome[i]})
		},
		func(i int, a int64, _ ports.RunCellReport) *ports.RunCellReport {
			if i == 1 {
				if err := f.cell.Seal(context.Background(), lost, "pod-a"); err != nil {
					t.Fatalf("seal the key of a fenced producer: %v", err)
				}
			}
			r := completeAt(ids[i], a)
			return &r
		})
	if !runs[0].DeadlineExpired || runs[0].State != ports.WorkflowRunAwaitingOutput {
		t.Fatalf("with an open intent the deadline left the run %s, expired %v; want AwaitingOutput, expired",
			runs[0].State, runs[0].DeadlineExpired)
	}
	if runs[1].State != ports.WorkflowRunUnknown || runs[1].UnknownReason != "EvidenceLost" {
		t.Fatalf("with a fenced producer the deadline left the run %s (%s%s), want Unknown (EvidenceLost)",
			runs[1].State, runs[1].UnknownReason, runs[1].FailureReason)
	}
	if err := f.cell.Seal(context.Background(), open, "pod-a"); err != nil {
		t.Fatalf("seal the key of a failed producer: %v", err)
	}
	run := f.get(t, open)
	if run.State != ports.WorkflowRunFailed || run.FailureReason != "OutputDeadline" {
		t.Fatalf("once the intent is resolved the run is %s (%s), want Failed (OutputDeadline)", run.State, run.FailureReason)
	}
}

// A slot nobody evaluated in time is a gap: the pair of the slot before it does not carry
// over to the slot after it. Slots S, A and B all have a fresh report and a probe; S is
// evaluated, A is not, and B, evaluated next, is a reference again instead of counting.
func TestOutputDeadlineTreatsAnUnevaluatedSlotAsAGap(t *testing.T) {
	f := newWorkflowRunFixture(t)
	id := f.deadlineRun(t, "deadline-unevaluated")
	s := f.nextSlot(t)
	f.report(t, completeAt(id, s))
	f.probe(t)
	a := f.nextSlot(t)
	f.tick(t, id)
	f.report(t, completeAt(id, a))
	f.probe(t)
	b := f.nextSlot(t)
	f.report(t, completeAt(id, b))
	f.probe(t)
	f.nextSlot(t)
	run := f.tick(t, id)
	if run.State != ports.WorkflowRunAwaitingOutput || run.DeadlineCredit != 0 {
		t.Fatalf("after slot %d went unevaluated the run is %s with %d counted, want AwaitingOutput with none",
			a, run.State, run.DeadlineCredit)
	}
}

// A slot counts only with a completed probe of the results service: a slot in which the
// service was not observed adds nothing, even with fresh reports of the cell. The probes are
// global, so this test runs alone.
func TestOutputDeadlineNeedsTheResultsService(t *testing.T) {
	f := newWorkflowRunFixture(t)
	id := f.deadlineRun(t, "deadline-probe")
	runs := f.driveSlotsWith(t, []string{id},
		func(_ int, s int64) ports.RunCellReport { return completeAt(id, s) },
		func(_ int, a int64, _ ports.RunCellReport) *ports.RunCellReport { r := completeAt(id, a); return &r },
		func(int) bool { return true }, false)
	if runs[0].State != ports.WorkflowRunAwaitingOutput || runs[0].DeadlineCredit != 0 {
		t.Fatalf("a slot without a probe left the run %s with %d counted, want AwaitingOutput with none",
			runs[0].State, runs[0].DeadlineCredit)
	}
}

// The tenant's open workflows are counted against its plan, under the lock of its capacity:
// a start past the limit is refused, and a workflow stops counting once its run gave its
// capacity back.
func TestStartCountsTheOpenWorkflowsAgainstThePlan(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "limit")
	in := startRequest(wfrTenant, env, rev, "limit-1", "agent")
	in.MaxOpenWorkflows = 1
	first := f.start(t, in)
	next := startRequest(wfrTenant, env, rev, "limit-2", "agent")
	next.MaxOpenWorkflows = 1
	_, err := f.runs.Start(asTenant(wfrTenant), next)
	wantRunErr(t, err, ports.ErrRunConcurrencyLimit, "a second open workflow on a plan of one")
	f.running(t, first.RunID)
	if _, err := f.runs.Cancel(asTenant(wfrTenant), wfrTenant, first.RunID); err != nil {
		t.Fatal(err)
	}
	f.stopped(t, first.RunID)
	if _, err := f.runs.Start(asTenant(wfrTenant), next); err != nil {
		t.Fatalf("a start once the first workflow gave its capacity back: %v", err)
	}
}

// The serving roles reach only the functions of their part: the cell's worker never starts
// or resolves a run, and the request role never speaks for the cell or the results service.
func TestRolesReachOnlyTheirFunctions(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "roles")
	ctx := asTenant(wfrTenant)
	for _, q := range []string{
		`SELECT workflow_run_admit($1::uuid, 'job-1', 'pod-a')`,
		`SELECT workflow_run_grant_upload($1::uuid, 'job-1', 'pod-a')`,
		`SELECT workflow_run_tick_deadline($1::uuid)`,
		`SELECT workflow_run_cell_ack('cell-0', $1::uuid, 1::smallint, 'wr')`,
	} {
		if _, err := f.request.Pool.Exec(ctx, q, started.RunID); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("the request role ran %q: %v", q, err)
		}
	}
	for _, q := range []string{
		`SELECT workflow_run_resolve('` + wfrTenant + `', $1::uuid)`,
		`SELECT * FROM workflow_retry('` + wfrTenant + `', $1::uuid, gen_random_uuid(), repeat('a', 64), 1)`,
		`UPDATE workflow_runs SET state = 'Failed' WHERE run_id = $1::uuid`,
	} {
		if _, err := f.worker.Exec(context.Background(), q, started.RunID); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("the worker role ran %q: %v", q, err)
		}
	}
}
