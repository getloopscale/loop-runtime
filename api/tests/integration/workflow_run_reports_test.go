// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// Reports that arrive late, requests and collections that race, and the identity of a
// request: the cases the model checks with LateReports (WorkflowRun.tla) and RunCommands.tla,
// on the same fixture as workflow_runs_test.go.

// A report the agent made before the Job existed arrives after the gate bound the Job: it
// shows the name empty, but it was made before any Job was adopted, so it says nothing about
// the bound Job (GoneNeedsAdopted). The run keeps running.
func TestAReportMadeBeforeTheJobDoesNotLoseIt(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "late-before-job")
	f.ack(t, started.RunID, ports.RunCellCreate)
	early := reportOf(started.RunID, ports.RunCellCreate)
	early.PersistedJobUID, early.JobAtName = "", ""
	if !f.admit(t, started.RunID, wfrJob, "pod-a") {
		t.Fatal("the gate refused the first pod of a Pending run")
	}
	f.report(t, early)
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunRunning, "a report made before the Job existed")

	gone := reportOf(started.RunID, ports.RunCellCreate)
	gone.JobAtName = ""
	f.report(t, gone)
	run := f.get(t, started.RunID)
	if run.State != ports.WorkflowRunUnknown || run.UnknownReason != "JobLost" {
		t.Fatalf("a report made after the adoption that shows the Job gone left the run %s (%s), want Unknown (JobLost)",
			run.State, run.UnknownReason)
	}
}

// After the stop, a report shows the name empty, then a create that was still in flight puts
// a Job there and the next report shows it: the run is Cancelled only on a report that shows
// the name empty now, not on the older one (the latest report decides).
func TestAStopReportOfAnEmptyNameGivesWayToANewerOne(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "late-empty-name")
	f.running(t, started.RunID, "pod-a")
	if _, err := f.runs.Cancel(asTenant(wfrTenant), wfrTenant, started.RunID); err != nil {
		t.Fatal(err)
	}
	f.ack(t, started.RunID, ports.RunCellStop)
	empty := reportOf(started.RunID, ports.RunCellStop)
	empty.JobAtName = ""
	f.report(t, empty)
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunCancelling, "an admitted pod without its outcome")

	landed := reportOf(started.RunID, ports.RunCellStop)
	landed.JobAtName = "job-2"
	landed.Pods = []ports.RunPodReport{{UID: "pod-a", JobUID: wfrJob, Outcome: ports.PodFailed}}
	f.report(t, landed)
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunCancelling, "a Job at the name in the latest report")

	empty.ReportID = uuid.NewString()
	f.report(t, empty)
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunCancelled, "the name empty again")
}

// A report of the create, made before the stop, arrives after the agent acknowledged the
// stop: it shows the name empty, but a create still in flight may put a Job there after it, so
// it says nothing of the stop (EmptyNeedsStop). The run stays Cancelling.
func TestAReportMadeBeforeTheStopDoesNotEmptyTheName(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "late-before-stop")
	f.running(t, started.RunID, "pod-a")
	if _, err := f.runs.Cancel(asTenant(wfrTenant), wfrTenant, started.RunID); err != nil {
		t.Fatal(err)
	}
	f.ack(t, started.RunID, ports.RunCellStop)
	early := reportOf(started.RunID, ports.RunCellCreate)
	early.JobAtName = ""
	early.Pods = []ports.RunPodReport{{UID: "pod-a", JobUID: wfrJob, Outcome: ports.PodFailed}}
	f.report(t, early)
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunCancelling, "a report made before the stop")
	f.stopped(t, started.RunID)
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunCancelled, "the report of the stop")
}

// A run whose WorkflowRun is gone before any Job was bound is held as Unknown, and with no
// Job bound no condition can be read (ResolveCond): the owner may resolve it.
func TestAPendingRunWhoseWorkflowRunIsGoneCanBeResolved(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "pending-gone")
	f.ack(t, started.RunID, ports.RunCellCreate)
	r := reportOf(started.RunID, ports.RunCellCreate)
	r.WorkflowRunUID, r.PersistedJobUID, r.JobAtName = "", "", ""
	f.report(t, r)
	run := f.get(t, started.RunID)
	if run.State != ports.WorkflowRunUnknown || run.UnknownReason != "RunLost" {
		t.Fatalf("a Pending run whose WorkflowRun is gone is %s (%s), want Unknown (RunLost)", run.State, run.UnknownReason)
	}
	resolved, err := f.runs.Resolve(asTenant(wfrTenant), wfrTenant, started.RunID)
	if err != nil {
		t.Fatalf("a resolution of an Unknown run with no Job bound: %v", err)
	}
	if resolved.State != ports.WorkflowRunFailed || resolved.FailureReason != "Resolved" {
		t.Fatalf("the resolution left the run %s (%s), want Failed (Resolved)", resolved.State, resolved.FailureReason)
	}
}

// A run held as Unknown whose stop the cell already reported, with nothing at its name and
// every outcome known, ends Cancelled as soon as the owner cancels it: nothing else would
// decide it again.
func TestCancelOfAStoppedUnknownRunEndsIt(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "cancel-stopped-unknown")
	f.running(t, started.RunID, "pod-a")
	gone := reportOf(started.RunID, ports.RunCellCreate)
	gone.JobAtName = ""
	gone.Pods = []ports.RunPodReport{{UID: "pod-a", JobUID: wfrJob, Outcome: ports.PodFailed}}
	f.report(t, gone)
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunUnknown, "a Job gone without a condition")
	f.stopped(t, started.RunID)
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunUnknown, "the stop of an Unknown run")
	run, err := f.runs.Cancel(asTenant(wfrTenant), wfrTenant, started.RunID)
	if err != nil {
		t.Fatal(err)
	}
	wantState(t, run, ports.WorkflowRunCancelled, "the cancel of an Unknown run the cell reported stopped")
}

// A run held as Unknown with an eligible output, whose Job's Complete nobody read, does not
// succeed (SuccessNeedsComplete); the Complete read later from the WorkflowRun's status lets
// it.
func TestAnUnknownRunWithAnEligibleOutputWaitsForComplete(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "unknown-eligible")
	f.granted(t, started.RunID, "pod-a")
	f.record(t, outputOf(started.RunID, wfrJob, "pod-a", "an output"))
	gone := reportOf(started.RunID, ports.RunCellCreate)
	gone.JobAtName = ""
	gone.Pods = []ports.RunPodReport{succeeded("pod-a")}
	f.report(t, gone)
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunUnknown, "an eligible output and no Complete read")
	status := complete(reportOf(started.RunID, ports.RunCellCreate), succeeded("pod-a"))
	status.JobAtName = ""
	f.report(t, status)
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunSucceeded, "the Complete read from the WorkflowRun's status")
}

// The stop releases the reservation of a run that ended only with the outcome of every pod
// the gate admitted (ReleaseNeedsOutcomes): a pod still running holds it.
func TestReleaseWaitsForEveryAdmittedPod(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "release-outcomes")
	f.running(t, started.RunID, "pod-a", "pod-b")
	failed := reportOf(started.RunID, ports.RunCellCreate)
	failed.JobCondition, failed.ConditionOf = ports.JobConditionFailed, wfrJob
	f.report(t, failed)
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunFailed, "a Failed Job")
	f.stopped(t, started.RunID, ports.RunPodReport{UID: "pod-a", JobUID: wfrJob, Outcome: ports.PodFailed})
	if f.get(t, started.RunID).ReservationReleased {
		t.Fatal("the reservation went while an admitted pod's outcome is unknown")
	}
	f.stopped(t, started.RunID, ports.RunPodReport{UID: "pod-b", JobUID: wfrJob, Outcome: ports.PodFailed})
	if !f.get(t, started.RunID).ReservationReleased {
		t.Fatal("the reservation stayed once every outcome was known")
	}
}

// Cancelling blocks the failure the output deadline decides (CancelBlocksDeadline): a
// deadline that ran out while an intent was open, then a cancel, then the intent resolved,
// leaves the run Cancelling.
func TestCancellingBlocksTheDeadline(t *testing.T) {
	f := newWorkflowRunFixture(t)
	id := f.deadlineRun(t, "deadline-cancel", "pod-a")
	runs := f.driveSlots(t, []string{id},
		func(_ int, s int64) ports.RunCellReport {
			return completeAt(id, s, ports.RunPodReport{UID: "pod-a", JobUID: wfrJob, Outcome: ports.PodFailed})
		},
		func(_ int, a int64, _ ports.RunCellReport) *ports.RunCellReport { r := completeAt(id, a); return &r })
	if !runs[0].DeadlineExpired || runs[0].State != ports.WorkflowRunAwaitingOutput {
		t.Fatalf("with an open intent the deadline left the run %s, expired %v", runs[0].State, runs[0].DeadlineExpired)
	}
	if _, err := f.runs.Cancel(asTenant(wfrTenant), wfrTenant, id); err != nil {
		t.Fatal(err)
	}
	if err := f.cell.Seal(context.Background(), id, "pod-a"); err != nil {
		t.Fatalf("seal the key of a failed producer: %v", err)
	}
	wantState(t, f.tick(t, id), ports.WorkflowRunCancelling, "a deadline that ran out before the cancel")
}

// The output deadline never fails a run while a producer that recorded an output has no
// outcome yet (DeadlinePods): its success may still come, and then the run succeeds.
func TestOutputDeadlineWaitsForTheOutcomeOfAProducer(t *testing.T) {
	f := newWorkflowRunFixture(t)
	id := f.deadlineRun(t, "deadline-producer", "pod-a")
	f.record(t, outputOf(id, wfrJob, "pod-a", "an output"))
	runs := f.driveSlots(t, []string{id},
		func(_ int, s int64) ports.RunCellReport { return completeAt(id, s) },
		func(_ int, a int64, _ ports.RunCellReport) *ports.RunCellReport { r := completeAt(id, a); return &r })
	if !runs[0].DeadlineExpired || runs[0].State != ports.WorkflowRunAwaitingOutput {
		t.Fatalf("with a producer that recorded an output and has no outcome the deadline left the run %s, expired %v",
			runs[0].State, runs[0].DeadlineExpired)
	}
	f.report(t, complete(reportOf(id, ports.RunCellCreate), succeeded("pod-a")))
	wantState(t, f.get(t, id), ports.WorkflowRunSucceeded, "the producer's success after the deadline ran out")
}

// The outbox keeps a command until the agent acknowledges it (OutboxUntilAck): pulled twice,
// the run is due twice; acknowledged, it is not.
func TestARunStaysDueUntilItsAcknowledgement(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "due-until-ack")
	due := func() bool {
		t.Helper()
		runs, err := f.cell.DueInCell(context.Background(), wfrCell, 1000)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range runs {
			if d.RunID == started.RunID {
				return true
			}
		}
		return false
	}
	if !due() || !due() {
		t.Fatal("a run whose create was not acknowledged is not due on every pull")
	}
	f.ack(t, started.RunID, ports.RunCellCreate)
	if due() {
		t.Fatal("a run whose create was acknowledged is still due")
	}
}

// Two starts with one environment and operation ID but different components are two requests
// (the identity is environment, operation and component).
func TestStartIdentityIncludesTheComponent(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "identity")
	first := startRequest(wfrTenant, env, rev, "identity-plan", "plan")
	second := startRequest(wfrTenant, env, rev, "identity-act", "act")
	second.OperationID = first.OperationID
	a := f.start(t, first)
	b := f.start(t, second)
	if a.Replayed || b.Replayed || a.RunID == b.RunID {
		t.Fatalf("two components of one operation got %+v and %+v, want two new runs", a, b)
	}
	again := f.start(t, second)
	if !again.Replayed || again.RunID != b.RunID {
		t.Fatalf("the second component's request again got %+v, want run %s replayed", again, b.RunID)
	}
}

// A start reads what its operation recorded in two statements, each with a snapshot of its
// own. When an identical start commits between the two, the second statement sees that
// start's run and must not take it for a retry with another request: the start is a replay.
// The test holds the advisory lock the reads take between them, so the second start waits
// there while the first one commits: the interleaving is forced, not left to chance. (A table
// lock cannot force it: a statement waiting for one keeps the snapshot it took before.)
func TestAStartCommittedBetweenTheTwoReadsOfARequestIsAReplay(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, rev := f.environment(t, wfrTenant, "two-reads")
	in := startRequest(wfrTenant, env, rev, "two-reads", "agent")
	ctx := asTenant(wfrTenant)

	conn, err := f.admin.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	const between = `hashtextextended('workflow-request-between-reads', 0)`
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(`+between+`)`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock_all()`) }()
	var (
		second    ports.StartedRun
		secondErr error
		done      = make(chan struct{})
	)
	go func() {
		defer close(done)
		second, secondErr = f.runs.Start(ctx, in)
	}()
	// The second start read no workflow and waits between its two reads.
	waitForWaiters(t, f.admin, 1)
	// The same session holds the lock, so the first start passes it; it runs in the tenant's
	// scope, which the request pool sets on its own connections.
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, wfrTenant); err != nil {
		t.Fatal(err)
	}
	holder := &store.PostgresWorkflowRuns{DB: &db.PgxTxAdapter{Tx: tx}}
	first, err := holder.Start(ctx, in)
	if err != nil {
		t.Fatalf("the first start: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock(`+between+`)`); err != nil {
		t.Fatal(err)
	}
	<-done
	if secondErr != nil || !second.Replayed || second.RunID != first.RunID {
		t.Fatalf("the second start got %+v, %v; want the first one's run %s replayed", second, secondErr, first.RunID)
	}
}

// The cell may lose a condition the API already read: the Job and the WorkflowRun's status go
// after the run failed. The report of the stop says so, and it is accepted with the name
// empty and the pods' outcomes, so the reservation goes back.
func TestALostConditionAfterTheConditionWasReadIsIgnored(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "lost-after-read")
	f.running(t, started.RunID, "pod-a")
	failed := reportOf(started.RunID, ports.RunCellCreate)
	failed.JobCondition, failed.ConditionOf = ports.JobConditionFailed, wfrJob
	f.report(t, failed)
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunFailed, "a Failed Job")
	f.ack(t, started.RunID, ports.RunCellStop)
	stop := reportOf(started.RunID, ports.RunCellStop)
	stop.JobAtName, stop.ConditionLost = "", true
	stop.Pods = []ports.RunPodReport{{UID: "pod-a", JobUID: wfrJob, Outcome: ports.PodFailed}}
	f.report(t, stop)
	run := f.get(t, started.RunID)
	if !run.ReservationReleased || run.JobCondition != ports.JobConditionFailed {
		t.Fatalf("after the stop the run is released %v with condition %s, want released with failed",
			run.ReservationReleased, run.JobCondition)
	}
}

// A condition that arrives once the run recorded its loss is ignored (LostIsFinal): the key
// of a producer may already be sealed and the run resolved on that loss.
func TestAConditionArrivingAfterItsLossIsIgnored(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "cond-after-loss")
	f.running(t, started.RunID, "pod-a")
	lost := reportOf(started.RunID, ports.RunCellCreate)
	lost.JobAtName, lost.ConditionLost = "", true
	lost.Pods = []ports.RunPodReport{succeeded("pod-a")}
	f.report(t, lost)
	if run := f.get(t, started.RunID); run.State != ports.WorkflowRunUnknown || !run.ConditionLost {
		t.Fatalf("a lost Job without a condition left the run %s, condition lost %v", run.State, run.ConditionLost)
	}
	f.report(t, complete(reportOf(started.RunID, ports.RunCellCreate), succeeded("pod-a")))
	run := f.get(t, started.RunID)
	if run.State != ports.WorkflowRunUnknown || run.JobCondition != ports.JobConditionNone {
		t.Fatalf("a Complete after the loss left the run %s with condition %s, want Unknown with none",
			run.State, run.JobCondition)
	}
}

// A retry and a delivery that locks the environment and then a run of it (an environment's
// deletion cancels its runs) take the rows in one order: the environment first. The retry
// waits for the delivery instead of holding the workflow while it waits for the environment.
func TestRetryAndADeliveryOnItsEnvironmentDoNotDeadlock(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, previous := f.failedAttempt(t, "retry-order")
	ctx := context.Background()
	tx, err := f.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM delivery_environments WHERE environment_uid = $1 FOR NO KEY UPDATE`,
		env.UID); err != nil {
		t.Fatal(err)
	}
	type result struct {
		run ports.StartedRun
		err error
	}
	done := make(chan result, 1)
	go func() {
		got, err := f.runs.Retry(asTenant(wfrTenant), retryOf(previous, "retry beside a delivery"))
		done <- result{got, err}
	}()
	waitForWaiters(t, f.admin, 1)
	if _, err := tx.Exec(ctx, `SELECT 1 FROM workflows w JOIN workflow_runs r ON r.workflow_id = w.workflow_id
		WHERE r.run_id = $1 FOR NO KEY UPDATE OF w`, previous.RunID); err != nil {
		t.Fatalf("the delivery's lock of the workflow: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if r := <-done; r.err != nil || r.run.Replayed {
		t.Fatalf("the retry got %+v, %v; want a new attempt", r.run, r.err)
	}
}

// waitForWaiters waits until n backends wait on a lock of any kind.
func waitForWaiters(t *testing.T, admin *pgxpool.Pool, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var got int
		if err := admin.QueryRow(context.Background(), `SELECT count(*) FROM pg_locks WHERE NOT granted`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got >= n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("fewer than %d backends waited on a lock", n)
}

// Two collections of one losing output at once both get true: the second reads the output
// again under the run's lock instead of acting on what it read before.
func TestConcurrentCollectionsOfAnOutputAgree(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "collect-race")
	f.granted(t, started.RunID, "pod-a", "pod-b")
	f.report(t, complete(reportOf(started.RunID, ports.RunCellCreate)))
	f.record(t, outputOf(started.RunID, wfrJob, "pod-a", "winner"))
	loser := f.record(t, outputOf(started.RunID, wfrJob, "pod-b", "loser"))
	f.report(t, complete(reportOf(started.RunID, ports.RunCellCreate), succeeded("pod-a"), succeeded("pod-b")))
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunSucceeded, "the first recorded output's producer succeeded")

	ctx := context.Background()
	tx, err := f.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM workflows w JOIN workflow_runs r ON r.workflow_id = w.workflow_id
		WHERE r.run_id = $1 FOR UPDATE OF w`, started.RunID); err != nil {
		t.Fatal(err)
	}
	type result struct {
		ok  bool
		err error
	}
	results := make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func() {
			ok, err := f.cell.CollectOutput(ctx, loser)
			results <- result{ok, err}
		}()
	}
	waitForWaiters(t, f.admin, 2)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if r := <-results; r.err != nil || !r.ok {
			t.Fatalf("a collection of a losing output got %v, %v; want true", r.ok, r.err)
		}
	}
}

// failedAttempt is a one-stage workflow whose first attempt failed and gave its capacity back.
func (f workflowRunFixture) failedAttempt(t *testing.T, name string) (ports.DeliveryEnvironment, ports.StartedRun) {
	t.Helper()
	env, rev := f.environment(t, wfrTenant, name)
	started := f.start(t, startRequest(wfrTenant, env, rev, name, "agent"))
	f.running(t, started.RunID)
	r := reportOf(started.RunID, ports.RunCellCreate)
	r.JobCondition, r.ConditionOf = ports.JobConditionFailed, wfrJob
	f.report(t, r)
	f.stopped(t, started.RunID)
	if run := f.get(t, started.RunID); run.State != ports.WorkflowRunFailed || !run.ReservationReleased {
		t.Fatalf("the first attempt is %s, released %v; want Failed and released", run.State, run.ReservationReleased)
	}
	return env, started
}

func retryOf(previous ports.StartedRun, content string) ports.RetryRunRequest {
	return ports.RetryRunRequest{
		TenantID: wfrTenant, PreviousRunID: previous.RunID, OperationID: uuid.NewString(),
		RequestDigest: store.SnapshotDigest([]byte(content)), MaxOpenWorkflows: 10,
	}
}

// A retry and a move of the environment's placement at once: the retry waits for the move to
// commit and is refused in the new placement (RetryKeepsPlacement), instead of inserting the
// new attempt in the placement the move is replacing.
func TestRetryWaitsForAPlacementMoveInFlight(t *testing.T) {
	f := newWorkflowRunFixture(t)
	env, previous := f.failedAttempt(t, "retry-move")
	ctx := context.Background()
	tx, err := f.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE delivery_environments SET placement_epoch = placement_epoch + 1
		WHERE environment_uid = $1`, env.UID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.runs.Retry(asTenant(wfrTenant), retryOf(previous, "retry during a move"))
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the retry did not wait for the placement move in flight: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wantRunErr(t, <-done, ports.ErrRunPlacementMoved, "a retry that waited for the move")
}

// A retry behind slow work that holds its workflow's lock gets ErrRunBusy within its budget:
// every wait of a request is bounded, not only the wait for the lock of its identity.
func TestRetryBehindAHeldRowLockIsBusyWithinItsBudget(t *testing.T) {
	f := newWorkflowRunFixture(t)
	_, previous := f.failedAttempt(t, "retry-busy")
	ctx := context.Background()
	tx, err := f.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM workflows w JOIN workflow_runs r ON r.workflow_id = w.workflow_id
		WHERE r.run_id = $1 FOR UPDATE OF w`, previous.RunID); err != nil {
		t.Fatal(err)
	}
	in := retryOf(previous, "retry behind a lock")
	begin := time.Now()
	_, err = f.runs.Retry(asTenant(wfrTenant), in)
	wantRunErr(t, err, ports.ErrRunBusy, "a retry behind a held workflow lock")
	if took := time.Since(begin); took > 3*time.Second {
		t.Fatalf("the busy answer took %s, past the two-second budget and a second of slack", took)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := f.runs.Retry(asTenant(wfrTenant), in); err != nil || got.Replayed {
		t.Fatalf("the retry once the lock is free got %+v, %v; want a new attempt", got, err)
	}
}

// A retry is identified like a start (ReplayRecheck, DigestChecked): two identical retries
// at once get one attempt, and the same operation with another digest is refused.
func TestRetryReplaysTheSameRequestAndRefusesAnother(t *testing.T) {
	f := newWorkflowRunFixture(t)
	_, previous := f.failedAttempt(t, "retry-replay")
	in := retryOf(previous, "retry once")
	ctx := asTenant(wfrTenant)

	tx, err := f.request.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	holder := &store.PostgresWorkflowRuns{DB: &db.PgxTxAdapter{Tx: tx}}
	first, err := holder.Retry(ctx, in)
	if err != nil {
		t.Fatalf("the first retry: %v", err)
	}
	var (
		second    ports.StartedRun
		secondErr error
		done      = make(chan struct{})
	)
	go func() {
		defer close(done)
		second, secondErr = f.runs.Retry(ctx, in)
	}()
	waitForWaiters(t, f.admin, 1)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if secondErr != nil || !second.Replayed || second.RunID != first.RunID {
		t.Fatalf("the second retry got %+v, %v; want the first one's run %s replayed", second, secondErr, first.RunID)
	}
	other := in
	other.RequestDigest = store.SnapshotDigest([]byte("another retry"))
	_, err = f.runs.Retry(ctx, other)
	wantRunErr(t, err, ports.ErrRunRequestConflict, "the same retry operation with another digest")
}
