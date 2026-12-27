// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

var workflowRunMigrations = []string{
	"000108_workflow_runs", "000109_workflow_run_requests", "000110_workflow_run_cell",
	"000111_workflow_run_outputs", "000112_workflow_run_decisions", "000115_workflow_run_output_tombstones",
}

// The workflow run migrations roll back, newest first, and apply again, as the schema's
// owner, in a transaction the test rolls back.
func TestWorkflowRunMigrationsRollBackAndApplyAgain(t *testing.T) {
	f := newWorkflowRunFixture(t)
	ctx := context.Background()
	tx, err := f.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE loop_runtime`); err != nil {
		t.Fatal(err)
	}
	for i := len(workflowRunMigrations) - 1; i >= 0; i-- {
		if _, err := tx.Exec(ctx, migrationStatements(t, workflowRunMigrations[i]+".down.sql")); err != nil {
			t.Fatalf("roll back %s: %v", workflowRunMigrations[i], err)
		}
	}
	var left int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_proc WHERE proname LIKE 'workflow%'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("after the roll back %d workflow functions are left, %v; want none", left, err)
	}
	for _, m := range workflowRunMigrations {
		if _, err := tx.Exec(ctx, migrationStatements(t, m+".up.sql")); err != nil {
			t.Fatalf("apply %s again: %v", m, err)
		}
	}
}

// tenantTx is a transaction on the superuser's pool in the tenant's scope, at the isolation
// level given, and a store that runs on it.
func (f workflowRunFixture) tenantTx(t *testing.T, iso pgx.TxIsoLevel) (pgx.Tx, *store.PostgresWorkflowRuns) {
	t.Helper()
	ctx := context.Background()
	tx, err := f.admin.BeginTx(ctx, pgx.TxOptions{IsoLevel: iso})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, wfrTenant); err != nil {
		t.Fatal(err)
	}
	return tx, &store.PostgresWorkflowRuns{DB: &db.PgxTxAdapter{Tx: tx}}
}

// A start or a retry reads again under its locks what another request committed, which only
// READ COMMITTED shows it: in REPEATABLE READ both are refused before they read anything.
func TestARequestOutsideReadCommittedIsRefused(t *testing.T) {
	f := newWorkflowRunFixture(t)
	ctx := asTenant(wfrTenant)
	env, rev := f.environment(t, wfrTenant, "isolation")
	_, holder := f.tenantTx(t, pgx.RepeatableRead)
	_, err := holder.Start(ctx, startRequest(wfrTenant, env, rev, "isolation", "agent"))
	wantRunErr(t, err, ports.ErrRunInvalidRequest, "a start in REPEATABLE READ")

	_, previous := f.failedAttempt(t, "isolation-retry")
	_, holder = f.tenantTx(t, pgx.RepeatableRead)
	_, err = holder.Retry(ctx, retryOf(previous, "isolation"))
	wantRunErr(t, err, ports.ErrRunInvalidRequest, "a retry in REPEATABLE READ")
}

// waitForWaiterOr waits until a backend waits on a lock or done is closed.
func waitForWaiterOr(t *testing.T, admin *pgxpool.Pool, done <-chan struct{}) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			return
		default:
		}
		var got int
		if err := admin.QueryRow(context.Background(), `SELECT count(*) FROM pg_locks WHERE NOT granted`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got >= 1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the second start neither waited on a lock nor returned")
}

// Two starts of different identities on a plan of one, the first not committed yet: the
// second waits for the tenant's capacity lock, then counts the first and is refused.
func TestConcurrentStartsOnAPlanOfOneAdmitOne(t *testing.T) {
	f := newWorkflowRunFixture(t)
	ctx := asTenant(wfrTenant)
	env, rev := f.environment(t, wfrTenant, "plan-of-one")
	x := startRequest(wfrTenant, env, rev, "plan-x", "agent")
	y := startRequest(wfrTenant, env, rev, "plan-y", "agent")
	x.MaxOpenWorkflows, y.MaxOpenWorkflows = 1, 1
	tx, holder := f.tenantTx(t, pgx.ReadCommitted)
	if _, err := holder.Start(ctx, x); err != nil {
		t.Fatalf("the first start: %v", err)
	}
	var (
		secondErr error
		done      = make(chan struct{})
	)
	go func() {
		defer close(done)
		_, secondErr = f.runs.Start(ctx, y)
	}()
	waitForWaiterOr(t, f.admin, done)
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-done
	if secondErr == nil {
		t.Fatal("both starts of a plan of one were admitted")
	}
	wantRunErr(t, secondErr, ports.ErrRunConcurrencyLimit, "the second start of a plan of one")
}

// Two transactions that each start more than one workflow can wait on each other: one holds
// identity X and the capacity and asks for Y, the other holds Y and waits for the capacity.
// PostgreSQL rolls one back, and its caller gets ErrRunBusy, which it may send again.
func TestTwoRequestsInOneTransactionThatDeadlockAreBusy(t *testing.T) {
	f := newWorkflowRunFixture(t)
	ctx := asTenant(wfrTenant)
	env, rev := f.environment(t, wfrTenant, "deadlock")
	x := startRequest(wfrTenant, env, rev, "deadlock-x", "agent")
	y := startRequest(wfrTenant, env, rev, "deadlock-y", "agent")
	_, holder := f.tenantTx(t, pgx.ReadCommitted)
	if _, err := holder.Start(ctx, x); err != nil {
		t.Fatalf("start X: %v", err)
	}
	var (
		otherErr error
		done     = make(chan struct{})
	)
	go func() {
		defer close(done)
		_, otherErr = f.runs.Start(ctx, y)
	}()
	waitForWaiters(t, f.admin, 1)
	_, holderErr := holder.Start(ctx, y)
	<-done
	if (holderErr == nil) == (otherErr == nil) {
		t.Fatalf("the two transactions got %v and %v; want one of them rolled back", holderErr, otherErr)
	}
	failed := errors.Join(holderErr, otherErr)
	wantRunErr(t, failed, ports.ErrRunBusy, "the transaction PostgreSQL rolled back")
}

// A later stage's retry adds a run to a workflow that an earlier stage still holds capacity
// for: on a plan of one it is allowed, and a plan of none still refuses it.
func TestARetryOfALaterStageDoesNotCountItsWorkflowTwice(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "retry-chain")
	in := startRequest(wfrTenant, env, rev, "retry-chain", "plan", "act")
	in.MaxOpenWorkflows = 1
	started := f.start(t, in)
	f.granted(t, started.RunID, "pod-a")
	f.record(t, outputOf(started.RunID, wfrJob, "pod-a", "the plan"))
	f.report(t, complete(reportOf(started.RunID, ports.RunCellCreate), succeeded("pod-a")))
	runs := f.runsOfWorkflow(t, started.WorkflowID)
	if len(runs) != 2 || runs[0].ReservationReleased {
		t.Fatalf("the workflow has %d runs, the first released %v; want 2, the first holding its capacity",
			len(runs), len(runs) > 0 && runs[0].ReservationReleased)
	}
	second := runs[1]
	f.running(t, second.RunID)
	r := reportOf(second.RunID, ports.RunCellCreate)
	r.JobCondition, r.ConditionOf = ports.JobConditionFailed, wfrJob
	f.report(t, r)
	f.stopped(t, second.RunID)
	if run := f.get(t, second.RunID); run.State != ports.WorkflowRunFailed || !run.ReservationReleased {
		t.Fatalf("the second stage is %s, released %v; want Failed and released", run.State, run.ReservationReleased)
	}
	previous := ports.StartedRun{WorkflowID: started.WorkflowID, RunID: second.RunID}
	none := retryOf(previous, "retry act on none")
	none.MaxOpenWorkflows = 0
	_, err := f.runs.Retry(asTenant(wfrTenant), none)
	wantRunErr(t, err, ports.ErrRunConcurrencyLimit, "a retry on a plan of none")
	one := retryOf(previous, "retry act on one")
	one.MaxOpenWorkflows = 1
	if _, err := f.runs.Retry(asTenant(wfrTenant), one); err != nil {
		t.Fatalf("a retry of the second stage while the first holds the workflow's capacity, on a plan of one: %v", err)
	}
}

// Only the newest attempt of a stage may be retried: once attempt 2 ended, a retry of
// attempt 1 is refused.
func TestRetryOfAnOlderAttemptIsRefused(t *testing.T) {
	f := newWorkflowRunFixture(t)
	ctx := asTenant(wfrTenant)
	_, first := f.failedAttempt(t, "retry-older")
	second, err := f.runs.Retry(ctx, retryOf(first, "second"))
	if err != nil {
		t.Fatalf("the retry of the first attempt: %v", err)
	}
	f.running(t, second.RunID)
	r := reportOf(second.RunID, ports.RunCellCreate)
	r.JobCondition, r.ConditionOf = ports.JobConditionFailed, wfrJob
	f.report(t, r)
	f.stopped(t, second.RunID)
	_, err = f.runs.Retry(ctx, retryOf(first, "third"))
	wantRunErr(t, err, ports.ErrRunRetryNotAllowed, "a retry of an older attempt")
}

// The reservation stays while the cell's report of the stop still shows a Job at the run's
// name (ReleaseNeedsNoJob), even with every pod's outcome known.
func TestReleaseWaitsForTheNameToEmpty(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "release-name")
	f.running(t, started.RunID, "pod-a")
	failed := reportOf(started.RunID, ports.RunCellCreate)
	failed.JobCondition, failed.ConditionOf = ports.JobConditionFailed, wfrJob
	f.report(t, failed)
	f.ack(t, started.RunID, ports.RunCellStop)
	held := reportOf(started.RunID, ports.RunCellStop)
	held.Pods = []ports.RunPodReport{{UID: "pod-a", JobUID: wfrJob, Outcome: ports.PodFailed}}
	if got := f.report(t, held); got != ports.RunReportAccepted {
		t.Fatalf("the report of the stop with the Job at the name was %s, want accepted", got)
	}
	if f.get(t, started.RunID).ReservationReleased {
		t.Fatal("the reservation went with a Job at the run's name")
	}
	f.stopped(t, started.RunID, ports.RunPodReport{UID: "pod-a", JobUID: wfrJob, Outcome: ports.PodFailed})
	if !f.get(t, started.RunID).ReservationReleased {
		t.Fatal("the reservation stayed once the name was empty")
	}
}

// An output whose size differs from the declared one is not intact and never wins, even with
// the declared digest (SuccessNeedsIntact).
func TestAnOutputOfAnotherSizeIsNotIntact(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "size")
	f.granted(t, started.RunID, "pod-a", "pod-b")
	bad := outputOf(started.RunID, wfrJob, "pod-a", "written")
	bad.DeclaredSize = bad.SizeBytes + 1
	f.record(t, bad)
	good := f.record(t, outputOf(started.RunID, wfrJob, "pod-b", "good"))
	f.report(t, complete(reportOf(started.RunID, ports.RunCellCreate), succeeded("pod-a"), succeeded("pod-b")))
	run := f.get(t, started.RunID)
	wantState(t, run, ports.WorkflowRunSucceeded, "an intact output of a succeeded producer")
	if run.WinnerOutputID != good {
		t.Fatalf("an output of another size than declared won: the winner is %s, want %s", run.WinnerOutputID, good)
	}
}

func (f workflowRunFixture) deadlineRows(t *testing.T, runID string) int {
	t.Helper()
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT
		(SELECT count(*) FROM workflow_run_report_arrivals WHERE run_id = $1) +
		(SELECT count(*) FROM workflow_run_reports_used WHERE run_id = $1)`, runID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The deadline's rows of a run go once nothing reads them: when the deadline ran out, and when
// the run left AwaitingOutput. A report after either adds none.
func TestTheDeadlineKeepsNoRowsItWillNotRead(t *testing.T) {
	f := newWorkflowRunFixture(t)
	expired := f.deadlineRun(t, "deadline-rows", "pod-a")
	runs := f.driveSlots(t, []string{expired},
		func(_ int, s int64) ports.RunCellReport {
			return completeAt(expired, s, ports.RunPodReport{UID: "pod-a", JobUID: wfrJob, Outcome: ports.PodFailed})
		},
		func(_ int, a int64, _ ports.RunCellReport) *ports.RunCellReport {
			r := completeAt(expired, a)
			return &r
		})
	if !runs[0].DeadlineExpired || runs[0].State != ports.WorkflowRunAwaitingOutput {
		t.Fatalf("the run is %s, expired %v; want AwaitingOutput with the deadline run out", runs[0].State, runs[0].DeadlineExpired)
	}
	if n := f.deadlineRows(t, expired); n != 0 {
		t.Fatalf("after the deadline ran out the run keeps %d deadline rows, want none", n)
	}
	f.report(t, completeAt(expired, f.nextSlot(t)))
	if n := f.deadlineRows(t, expired); n != 0 {
		t.Fatalf("a report after the deadline ran out left %d deadline rows, want none", n)
	}

	succeeded := f.deadlineRun(t, "deadline-rows-success", "pod-a")
	f.report(t, completeAt(succeeded, f.nextSlot(t)))
	if n := f.deadlineRows(t, succeeded); n == 0 {
		t.Fatal("a report of a run awaiting its output recorded no arrival")
	}
	f.record(t, outputOf(succeeded, wfrJob, "pod-a", "the output"))
	f.report(t, completeAt(succeeded, f.nextSlot(t), ports.RunPodReport{UID: "pod-a", JobUID: wfrJob, Outcome: ports.PodSucceeded}))
	wantState(t, f.get(t, succeeded), ports.WorkflowRunSucceeded, "an intact output of a succeeded producer")
	if n := f.deadlineRows(t, succeeded); n != 0 {
		t.Fatalf("the rows of a run that left AwaitingOutput: %d left, want none", n)
	}
}

// A run that does not exist, or is outside the caller's scope, reads as ErrRunNotFound on
// both pools.
func TestReadingAMissingRunIsNotFound(t *testing.T) {
	f := newWorkflowRunFixture(t)
	missing := uuid.NewString()
	_, err := f.runs.Get(asTenant(wfrTenant), wfrTenant, missing)
	wantRunErr(t, err, ports.ErrRunNotFound, "a missing run on the request pool")
	_, err = f.cell.GetAcrossTenants(context.Background(), missing)
	wantRunErr(t, err, ports.ErrRunNotFound, "a missing run on the worker pool")
	other := f.startOne(t, "other-scope")
	_, err = f.runs.Get(asTenant(wfrOther), wfrOther, other.RunID)
	wantRunErr(t, err, ports.ErrRunNotFound, fmt.Sprintf("run %s of another tenant", other.RunID))
}
