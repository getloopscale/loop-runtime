// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/loop-runtime/api/internal/deliverydecision"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// A rollback through the outbox ends in the database, in the transaction that ends its
// operation, where no Go code counts it. The rollback counter of the background loops counts
// each one once, on the worker pool, after its record closed.

func rollbackCounter(f *rollbackFixture) *deliverydecision.RollbackCounter {
	return &deliverydecision.RollbackCounter{
		Store:  f.dispatch,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func rollbacksCounted(status string) float64 {
	return testutil.ToFloat64(metrics.RollbacksTotal.WithLabelValues(doutTenant, rollbackEnvironment, status))
}

// countPass runs one pass of counter and fails the test on its error.
func countPass(t *testing.T, counter *deliverydecision.RollbackCounter) int {
	t.Helper()
	n, err := counter.Pass(context.Background())
	if err != nil {
		t.Fatalf("rollback counter pass: %v", err)
	}
	return n
}

// startedRollback deploys v1 and v2 and asks for a rollback to v1, and returns its operation.
func startedRollback(t *testing.T, f *rollbackFixture) string {
	t.Helper()
	f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)
	f.deployed(t, "v2", ports.DeliveryTransitionSucceeded)
	if _, err := f.orch.Rollback(asTenant(doutTenant), f.rollbackTo("")); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	op, _, _, _ := f.rollbackOperation(t)
	return op
}

// A rollback through the outbox counts once when its operation ends: success when it
// succeeded, failed when it failed or was cancelled. One in flight is not counted yet, and a
// second pass counts nothing again.
func TestOperatorRollbackIsCountedOnceWhenItsOperationEnds(t *testing.T) {
	for _, c := range []struct {
		transition ports.DeliveryTransition
		status     string
	}{
		{ports.DeliveryTransitionSucceeded, metrics.RollbackSucceeded},
		{ports.DeliveryTransitionFailed, metrics.RollbackFailed},
		{ports.DeliveryTransitionCancelled, metrics.RollbackFailed},
	} {
		t.Run(string(c.transition), func(t *testing.T) {
			f := newRollbackFixture(t, "request")
			counter := rollbackCounter(f)
			countPass(t, counter) // the rollbacks earlier tests left ended and uncounted
			op := startedRollback(t, f)
			success, failed := rollbacksCounted(metrics.RollbackSucceeded), rollbacksCounted(metrics.RollbackFailed)

			if n := countPass(t, counter); n != 0 {
				t.Fatalf("a pass with the rollback in flight counted %d, want 0", n)
			}
			f.ended(t, op, c.transition)
			if n := countPass(t, counter); n != 1 {
				t.Fatalf("a pass after the rollback ended %s counted %d, want 1", c.transition, n)
			}
			if n := countPass(t, counter); n != 0 {
				t.Fatalf("a second pass counted %d, want 0: each rollback counts once", n)
			}

			wantSuccess, wantFailed := success, failed+1
			if c.status == metrics.RollbackSucceeded {
				wantSuccess, wantFailed = success+1, failed
			}
			if got := rollbacksCounted(metrics.RollbackSucceeded); got != wantSuccess {
				t.Fatalf("loop_runtime_rollbacks_total{status=success} = %v, want %v", got, wantSuccess)
			}
			if got := rollbacksCounted(metrics.RollbackFailed); got != wantFailed {
				t.Fatalf("loop_runtime_rollbacks_total{status=failed} = %v, want %v", got, wantFailed)
			}
		})
	}
}

// A rollback through GitOps counts where it ends, in the rollback orchestrator: its record,
// with no operation, is never counted again by the counter of the outbox's rollbacks.
func TestTheRollbackCounterLeavesAGitOpsRollback(t *testing.T) {
	f := newRollbackFixture(t, "request")
	counter := rollbackCounter(f)
	countPass(t, counter)
	if _, err := f.admin.Exec(context.Background(), `INSERT INTO rollbacks (id, tenant_id, project_id, environment,
		from_release_id, from_build_id, to_release_id, to_build_id, status, created_by, finished_at)
		VALUES ('rb-dout-gitops', $1, $2, $3, 'rel-a', 'bld-a', 'rel-b', 'bld-b', 'SUCCEEDED', $4, now())`,
		doutTenant, f.project, rollbackEnvironment, doutOwner); err != nil {
		t.Fatalf("record a GitOps rollback: %v", err)
	}
	t.Cleanup(func() {
		_, _ = f.admin.Exec(context.Background(), `DELETE FROM rollbacks WHERE id = 'rb-dout-gitops'`)
	})
	if n := countPass(t, counter); n != 0 {
		t.Fatalf("the counter counted %d GitOps rollbacks, want 0: the orchestrator counts them", n)
	}
}

// A claim holds the rollbacks it took until it commits. A second counter passing meanwhile,
// as a new leader does after a lease moved, leaves them to it without waiting for it, and finds
// them counted once it committed.
func TestTheRollbackCounterLeavesARollbackAnotherClaimHolds(t *testing.T) {
	f := newRollbackFixture(t, "worker")
	counter := rollbackCounter(f)
	countPass(t, counter)
	op := startedRollback(t, f)
	f.ended(t, op, ports.DeliveryTransitionSucceeded)

	ctx := context.Background()
	held, err := f.worker.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Rollback(ctx) }()
	var claimed int
	if err := held.QueryRow(ctx, `SELECT count(*) FROM delivery_claim_ended_rollbacks(100)`).Scan(&claimed); err != nil {
		t.Fatalf("hold a claim: %v", err)
	}
	if claimed != 1 {
		t.Fatalf("the held claim took %d rollbacks, want 1", claimed)
	}

	waiting, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	n, err := counter.Pass(waiting)
	if err != nil {
		t.Fatalf("a pass beside the held claim: %v; it waited for the claim instead of leaving its rollbacks", err)
	}
	if n != 0 {
		t.Fatalf("a pass beside the held claim counted %d, want 0: the claim holds them", n)
	}
	if err := held.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if n := countPass(t, counter); n != 0 {
		t.Fatalf("a pass after the held claim committed counted %d, want 0: it was counted by that claim", n)
	}
}
