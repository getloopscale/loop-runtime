// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The decision worker's failure path (#1630; formal/delivery/ActivationDecision.tla Fail):
// a pass whose decision does not certify the revision asks the progress deadline of the
// operation the decision named, and the operation ends as failed once its budget ran out.
// The step is the database's, so the deadline, the activation and the cancellation stay
// three outcomes of one conditional step.

// A deploy whose component never becomes Ready fails once its budget ran out, by the
// worker's pass and by nothing else: one deploy.failed with PROGRESS_DEADLINE_EXCEEDED,
// its release READY, PENDING and then SYNC_FAILED, and the ACTIVE pointer and release
// still those of the revision that was serving before.
func TestTheDecisionWorkerFailsAnOperationWhoseProgressDeadlineRanOut(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, first, rev1 := f.certified(t, w, "dw-deadline")
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	f.succeededOnce(t, env, first, rev1)

	second := uuid.NewString()
	in := operationRequest(env, ports.DeliveryOperationDeploy, second, "dw-deadline-bad")
	in.Snapshot = snapshotOf("dw-deadline-bad", "web")
	if got := f.requestOp(t, in); got.Outcome != ports.DeliveryRequestStarted {
		t.Fatalf("second deploy = %+v, want started", got)
	}
	f.acknowledged(t, env, "uid-2")
	rev2 := f.cellState(t, env).AckedRevision
	if rev2 <= rev1 {
		t.Fatalf("acknowledged revision %d, want the second deploy's, after %d", rev2, rev1)
	}
	bad, serving := releaseOf(env, "dw-deadline-bad"), releaseOf(env, "dw-deadline")
	steps := f.releaseSteps(t, bad, serving)

	s := uuid.NewString()
	f.observe(t, env.CellID, s, 1)
	f.statusIn(t, env, "uid-2", s, 1, false, component(env, rev2, "web", "Progressing"))
	if r := passOn(t, context.Background(), w, env); r.Err != nil || r.Decision.Outcome.Terminal() {
		t.Fatalf("pass inside the budget = %+v, want no terminal and no error", r)
	}
	f.ended(t, env, second, "in_flight", 0)

	f.elapse(t, env.CellID, progressBudget)
	f.observe(t, env.CellID, s, 2)
	f.statusIn(t, env, "uid-2", s, 2, false, component(env, rev2, "web", "Progressing"))
	r := wantPass(t, w, env, ports.DeliveryDecisionFailed)
	if r.Decision.OperationID != second || r.Decision.Revision != rev2 || !strings.Contains(r.Decision.Reason, "component web is Progressing") {
		t.Fatalf("decision = %+v, want failed for operation %s revision %d naming component web", r.Decision, second, rev2)
	}
	f.ended(t, env, second, "failed", 1)
	if _, code := f.operationState(t, env, second); code != "PROGRESS_DEADLINE_EXCEEDED" {
		t.Fatalf("operation %s ended with reason code %q, want PROGRESS_DEADLINE_EXCEEDED", second, code)
	}
	if e := f.events(t, env, second); e[0].Type != "deploy.failed" {
		t.Fatalf("terminal event = %s, want deploy.failed", e[0].Type)
	}
	if got := f.activeRevision(t, env); got == nil || *got != rev1 {
		t.Fatalf("active revision after the failure = %v, want the serving %d", got, rev1)
	}
	wantSteps(t, bad, steps(bad), releaseStep{"READY", "PENDING"}, releaseStep{"PENDING", "SYNC_FAILED"})
	wantSteps(t, serving, steps(serving))
	if got := f.releaseStatus(t, serving); got != "ACTIVE" {
		t.Fatalf("serving release is %s after the failure, want ACTIVE", got)
	}

	// The operation ended: the next pass takes the environment no more.
	results, err := w.Pass(context.Background())
	if err != nil {
		t.Fatalf("pass: %v", err)
	}
	if r, ok := resultOf(results, env); ok {
		t.Fatalf("a pass after the failure took %s again: %+v", env.UID, r)
	}
	f.ended(t, env, second, "failed", 1)
}

// A component the cell reports Stalled is a negative decision, and still not a failure
// while the budget lasts: a component that recovers in time activates.
func TestTheDecisionWorkerFailsNothingWithinTheDeadline(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, op, rev := f.newDeployed(t, "dw-within", "web")
	s := uuid.NewString()
	f.observe(t, env.CellID, s, 1)
	wantPass(t, w, env, ports.DeliveryDecisionNotReady)
	f.statusIn(t, env, "uid-1", s, 1, true, component(env, rev, "web", "Stalled"))
	f.elapse(t, env.CellID, progressBudget-5*time.Second)
	f.observe(t, env.CellID, s, 2)
	f.statusIn(t, env, "uid-1", s, 2, true, component(env, rev, "web", "Stalled"))
	r := wantPass(t, w, env, ports.DeliveryDecisionNegative)
	if r.Deadline.Outcome != ports.DeliveryDecisionWithinDeadline {
		t.Fatalf("deadline of the pass = %+v, want within_deadline", r.Deadline)
	}
	f.ended(t, env, op, "in_flight", 0)
	f.observe(t, env.CellID, s, 3)
	f.ready(t, env, rev, s, 3, "web")
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	f.succeededOnce(t, env, op, rev)
}

// The failure is written under READ COMMITTED whatever the session's default, in a worker
// transaction (#1615).
func TestTheDecisionWorkerFailsUnderReadCommitted(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, op, rev := f.newDeployed(t, "dw-fail-isolation", "web")
	s := uuid.NewString()
	f.spent(t, env, rev, s)
	written := f.recordIsolation(t, "platform_events", "NEW.idempotency_key LIKE 'delivery/' || '"+env.UID+"' || '/%'")
	wantPass(t, w, env, ports.DeliveryDecisionFailed)
	if got := written(); got != "read committed" {
		t.Fatalf("the failure was written under %q; want read committed", got)
	}
	f.ended(t, env, op, "failed", 1)
}

// The failure's transaction is repeated whole on a serialization failure, like the
// decision's, and fails once.
func TestTheDecisionWorkerRepeatsTheFailureOnATransientRefusal(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, op, rev := f.newDeployed(t, "dw-fail-again", "web")
	s := uuid.NewString()
	f.spent(t, env, rev, s)
	tried := f.failTerminals(t, env, "40001", "", 1)
	wantPass(t, w, env, ports.DeliveryDecisionFailed)
	if got := tried(); got != 2 {
		t.Fatalf("terminal inserts tried = %d, want the refused one and its repetition", got)
	}
	f.ended(t, env, op, "failed", 1)
}
