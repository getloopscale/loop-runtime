// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// setRecoveryMode puts an environment in a recovery mode, as delivery_begin_restore leaves it.
func (f workflowRunFixture) setRecoveryMode(t *testing.T, environmentUID, mode string) {
	t.Helper()
	if _, err := f.admin.Exec(context.Background(),
		`UPDATE delivery_environments SET recovery_mode = $2 WHERE environment_uid = $1`, environmentUID, mode); err != nil {
		t.Fatalf("set the recovery mode of %s to %s: %v", environmentUID, mode, err)
	}
}

// No run starts or is retried in an environment that recovers from a restore (LD020); the
// same requests succeed once it serves again.
func TestNoRunStartsOrIsRetriedWhileItsEnvironmentRecovers(t *testing.T) {
	f := newWorkflowRunFixture(t)
	ctx := asTenant(wfrTenant)
	env, previous := f.failedAttempt(t, "restore-requests")
	var rev int64
	if err := f.admin.QueryRow(context.Background(),
		`SELECT max(revision) FROM delivery_revisions WHERE environment_uid = $1`, env.UID).Scan(&rev); err != nil {
		t.Fatal(err)
	}
	in := startRequest(wfrTenant, env, rev, "restore-start", "agent")
	retry := retryOf(previous, "restore-retry")
	f.setRecoveryMode(t, env.UID, "recovering")
	_, err := f.runs.Start(ctx, in)
	wantRunErr(t, err, ports.ErrRunEnvironmentRecovering, "a start during a restore")
	_, err = f.runs.Retry(ctx, retry)
	wantRunErr(t, err, ports.ErrRunEnvironmentRecovering, "a retry during a restore")
	f.setRecoveryMode(t, env.UID, "serving")
	if _, err := f.runs.Start(ctx, in); err != nil {
		t.Fatalf("the start once the environment serves again: %v", err)
	}
	if _, err := f.runs.Retry(ctx, retry); err != nil {
		t.Fatalf("the retry once the environment serves again: %v", err)
	}
}

// A run in flight does not end while its environment recovers: the cell's report that would
// end it is refused (LD020) and leaves the run as it was, and the same report ends it once
// the environment serves again.
func TestARunEndsOnlyOnceItsEnvironmentServesAgain(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "restore-end")
	f.running(t, started.RunID)
	run := f.get(t, started.RunID)
	f.setRecoveryMode(t, run.EnvironmentUID, "recovery_required")
	failed := reportOf(started.RunID, ports.RunCellCreate)
	failed.JobCondition, failed.ConditionOf = ports.JobConditionFailed, wfrJob
	_, err := f.cell.Report(context.Background(), failed)
	wantRunErr(t, err, ports.ErrRunEnvironmentRecovering, "a report that would end a run during a restore")
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunRunning, "a run whose ending report came during a restore")
	f.setRecoveryMode(t, run.EnvironmentUID, "serving")
	f.report(t, failed)
	wantState(t, f.get(t, started.RunID), ports.WorkflowRunFailed, "the same report once the environment serves again")
}

// A decision and a restore at once: the restore holds the environments in EXCLUSIVE mode and
// has moved the environment out of Serving, not committed yet. The report that would end the
// run waits for it on the environment's row, then reads the mode it left and is refused,
// instead of ending the run on the mode it read before.
func TestADecisionWaitsForARestoreInFlight(t *testing.T) {
	f := newWorkflowRunFixture(t)
	started := f.startOne(t, "restore-race")
	f.running(t, started.RunID)
	run := f.get(t, started.RunID)
	ctx := context.Background()
	tx, err := f.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, q := range []string{`LOCK TABLE delivery_environments IN EXCLUSIVE MODE`,
		`UPDATE delivery_environments SET recovery_mode = 'recovering' WHERE environment_uid = '` + run.EnvironmentUID + `'`} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	failed := reportOf(started.RunID, ports.RunCellCreate)
	failed.JobCondition, failed.ConditionOf = ports.JobConditionFailed, wfrJob
	var (
		reportErr error
		done      = make(chan struct{})
	)
	go func() {
		defer close(done)
		_, reportErr = f.cell.Report(ctx, failed)
	}()
	waitForWaiterOr(t, f.admin, done)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if got := f.get(t, started.RunID); got.State != ports.WorkflowRunRunning {
		t.Fatalf("a decision during a restore in flight left the run %s (%s), want Running", got.State, got.FailureReason)
	}
	wantRunErr(t, reportErr, ports.ErrRunEnvironmentRecovering, "the report behind a restore in flight")
}
