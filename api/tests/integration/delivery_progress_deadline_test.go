// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The failure of an operation whose progress deadline ran out (migration delivery_progress_deadline_fail;
// formal/delivery/CellDeadlines.tla Fail, ActivationDecision.tla Fail). The function
// counts what the progress deadline counts (000105) under the decision's locks: only the
// time of reports of the operation in the cell's current session.

func (f decisionFixture) fail(t *testing.T, env ports.DeliveryEnvironment, op string) ports.DeliveryDecision {
	t.Helper()
	d, err := f.activator.FailOnProgressDeadline(context.Background(), env.UID, op)
	if err != nil {
		t.Fatalf("progress deadline of operation %s: %v", op, err)
	}
	return d
}

// progressing reports the environment's component Progressing for the revision, in
// report seq of session, after the cell's report opens it.
func (f decisionFixture) progressing(t *testing.T, env ports.DeliveryEnvironment, revision int64, session string, seq int64) {
	t.Helper()
	f.observe(t, env.CellID, session, seq)
	f.statusIn(t, env, "uid-1", session, seq, false, component(env, revision, "web", "Progressing"))
}

// An operation whose components never become Ready fails once the time counted for it
// reaches the budget, and only then: before, the call changes nothing; at the budget the
// operation ends with deploy.failed, PROGRESS_DEADLINE_EXCEEDED and the component that
// held it back, and its release goes SYNC_FAILED while the environment's ACTIVE release stays
// ACTIVE; after, every way to end it answers stale and no second event is written.
func TestProgressDeadlineFailsTheOperationOnce(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dl-fail-once", "web")
	released, serving := releaseOf(env, "dl-fail-once"), "rel-dl-serving-"+uuid.NewString()
	f.seedRelease(t, env, serving, "ACTIVE")
	steps := f.releaseSteps(t, released, serving)
	s := uuid.NewString()
	f.progressing(t, env, rev, s, 1)
	f.elapse(t, env.CellID, progressBudget-5*time.Second)
	f.progressing(t, env, rev, s, 2)
	if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionWithinDeadline || d.Outcome.Terminal() {
		t.Fatalf("progress deadline with 20 of 25 seconds counted = %+v, want within_deadline", d)
	}
	f.ended(t, env, op, "in_flight", 0)
	wantSteps(t, released, steps(released))

	f.elapse(t, env.CellID, 5*time.Second)
	f.progressing(t, env, rev, s, 3)
	d := f.fail(t, env, op)
	if d.Outcome != ports.DeliveryDecisionFailed || !d.Outcome.Terminal() || d.OperationID != op || d.Revision != rev {
		t.Fatalf("progress deadline with the budget counted = %+v, want failed for operation %s revision %d", d, op, rev)
	}
	if !strings.Contains(d.Reason, "component web is Progressing") {
		t.Fatalf("reason %q does not name the component that held the operation back", d.Reason)
	}
	f.ended(t, env, op, "failed", 1)
	if _, code := f.operationState(t, env, op); code != "PROGRESS_DEADLINE_EXCEEDED" {
		t.Fatalf("operation %s ended with reason code %q, want PROGRESS_DEADLINE_EXCEEDED", op, code)
	}
	if e := f.events(t, env, op); e[0].Type != "deploy.failed" || !strings.HasSuffix(e[0].Key, "/failed") {
		t.Fatalf("terminal event = %+v, want deploy.failed under delivery/<environment>/<operation>/failed", e[0])
	}
	if got := f.activeRevision(t, env); got != nil {
		t.Fatalf("active revision after the failure = %d, want none", *got)
	}
	wantSteps(t, released, steps(released), releaseStep{"READY", "PENDING"}, releaseStep{"PENDING", "SYNC_FAILED"})
	wantSteps(t, serving, steps(serving))
	if got := f.releaseStatus(t, serving); got != "ACTIVE" {
		t.Fatalf("the environment's ACTIVE release is %s after the failure, want ACTIVE", got)
	}

	if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionStale || !strings.Contains(d.Reason, "failed") {
		t.Fatalf("progress deadline again = %+v, want stale, ended as failed", d)
	}
	if d, err := f.reader.Cancel(asTenant(doutTenant), env.UID, op); err != nil || d.Outcome != ports.DeliveryDecisionStale {
		t.Fatalf("cancel after the failure = %+v, %v; want stale", d, err)
	}
	f.ended(t, env, op, "failed", 1)
}

// The deadline is judged only on what the cell observed for the operation: a cell that
// went silent, an environment whose latest word is that it could not be observed, and a
// session that replaced the counted one fail nothing, whatever time passed.
func TestProgressDeadlineFailsNothingTheCellDidNotObserve(t *testing.T) {
	t.Run("a silent cell", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "dl-silent", "web")
		s := uuid.NewString()
		f.progressing(t, env, rev, s, 1)
		f.elapse(t, env.CellID, observationTimeout+progressBudget)
		if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionObservationUnavailable {
			t.Fatalf("progress deadline of a silent cell = %+v, want observation_unavailable", d)
		}
		f.ended(t, env, op, "in_flight", 0)
	})
	t.Run("an environment the cell could not observe", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "dl-unobserved", "web")
		s := uuid.NewString()
		f.progressing(t, env, rev, s, 1)
		f.elapse(t, env.CellID, progressBudget)
		f.progressing(t, env, rev, s, 2)
		f.observe(t, env.CellID, s, 3)
		f.unavailable(t, env, s, 3)
		if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionObservationUnavailable {
			t.Fatalf("progress deadline after an unavailable report = %+v, want observation_unavailable", d)
		}
		f.ended(t, env, op, "in_flight", 0)
	})
	t.Run("a new session", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "dl-session", "web")
		f.progressing(t, env, rev, uuid.NewString(), 1)
		f.elapse(t, env.CellID, progressBudget)
		f.observe(t, env.CellID, uuid.NewString(), 1)
		if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionObservationUnavailable {
			t.Fatalf("progress deadline in a session that counted nothing = %+v, want observation_unavailable", d)
		}
		f.ended(t, env, op, "in_flight", 0)
	})
}

// ActivationDecision one-terminal: the failure and the activation are outcomes of one
// conditional step. An operation activated first answers stale to the deadline, and one
// failed first answers stale to the activation, each with its one event.
func TestProgressDeadlineAndActivationNeverBothWin(t *testing.T) {
	t.Run("the activation first", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "dl-activated", "web")
		s := uuid.NewString()
		f.progressing(t, env, rev, s, 1)
		f.elapse(t, env.CellID, progressBudget)
		r := f.request(t, env)
		f.observe(t, env.CellID, s, 2)
		f.ready(t, env, rev, s, 2, "web")
		f.wantDecision(t, env, r, ports.DeliveryDecisionActivated)
		if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionStale {
			t.Fatalf("progress deadline after the activation = %+v, want stale", d)
		}
		f.ended(t, env, op, "succeeded", 1)
	})
	t.Run("the failure first", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "dl-failed", "web")
		s := uuid.NewString()
		f.progressing(t, env, rev, s, 1)
		r := f.request(t, env)
		f.elapse(t, env.CellID, progressBudget)
		f.progressing(t, env, rev, s, 2)
		if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionFailed {
			t.Fatalf("progress deadline = %+v, want failed", d)
		}
		f.observe(t, env.CellID, s, 3)
		f.ready(t, env, rev, s, 3, "web")
		f.wantDecision(t, env, r, ports.DeliveryDecisionStale)
		f.ended(t, env, op, "failed", 1)
		if got := f.activeRevision(t, env); got != nil {
			t.Fatalf("active revision after the failure = %d, want none", *got)
		}
	})
}

// No failure while the environment recovers, and none of a budget the function refuses.
func TestProgressDeadlineRefusesARecoveringEnvironmentAndABadBudget(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dl-refused", "web")
	s := uuid.NewString()
	f.progressing(t, env, rev, s, 1)
	f.elapse(t, env.CellID, progressBudget)
	f.progressing(t, env, rev, s, 2)
	for _, budget := range []float64{0, -1, 86401} {
		var outcome string
		err := f.admin.QueryRow(context.Background(), `SELECT outcome FROM delivery_fail_on_progress_deadline($1, $2, $3)`,
			env.UID, op, budget).Scan(&outcome)
		if pgCode(err) != "LD006" {
			t.Fatalf("a budget of %v seconds: %v, want LD006", budget, err)
		}
	}
	// While recovering nothing is judged, a deadline that ran out or one that did not.
	early, earlyOp, earlyRev := f.newDeployed(t, "dl-refused-early", "web")
	f.progressing(t, early, earlyRev, s, 3)
	for _, e := range []struct {
		env ports.DeliveryEnvironment
		op  string
	}{{env, op}, {early, earlyOp}} {
		if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_environments SET recovery_mode = 'recovering' WHERE environment_uid = $1`, e.env.UID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.activator.FailOnProgressDeadline(context.Background(), e.env.UID, e.op); !errors.Is(err, ports.ErrDeliveryEnvironmentRecovering) {
			t.Fatalf("progress deadline of %s while recovering: %v, want ErrDeliveryEnvironmentRecovering", e.env.Environment, err)
		}
		f.ended(t, e.env, e.op, "in_flight", 0)
	}
}

// The failure takes the environment's row before it judges: a cancellation the tenant
// committed while the failure waited ends the operation, and the failure answers stale
// with no second event.
func TestProgressDeadlineWaitsForACancellationInFlight(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dl-cancel-held", "web")
	s := uuid.NewString()
	f.progressing(t, env, rev, s, 1)
	f.elapse(t, env.CellID, progressBudget)
	f.progressing(t, env, rev, s, 2)
	ctx := context.Background()
	held, holder := f.beginAdmin(t)
	// The tenant's cancellation, as the request pool runs it: the environment's rows are
	// visible to its tenant only.
	if _, err := held.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", env.TenantID); err != nil {
		t.Fatal(err)
	}
	var outcome string
	if err := held.QueryRow(ctx, `SELECT outcome FROM delivery_cancel($1, $2, $3)`, env.TenantID, env.UID, op).Scan(&outcome); err != nil || outcome != "cancelled" {
		t.Fatalf("cancellation in the held transaction = %q, %v", outcome, err)
	}
	done := make(chan ports.DeliveryDecision, 1)
	failed := make(chan error, 1)
	go func() {
		d, err := f.activator.FailOnProgressDeadline(ctx, env.UID, op)
		if err != nil {
			failed <- err
			return
		}
		done <- d
	}()
	f.waitBlockedCount(t, holder, 1)
	if err := held.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-failed:
		t.Fatalf("progress deadline after the cancellation committed: %v", err)
	case d := <-done:
		if d.Outcome != ports.DeliveryDecisionStale {
			t.Fatalf("progress deadline after the cancellation committed = %+v, want stale", d)
		}
	}
	f.ended(t, env, op, "cancelled", 1)
}

// A revision the latest status shows Ready is the activation's, however long the activator
// took: the deadline fails nothing, and the activation then ends the operation.
func TestProgressDeadlineLeavesAReadyRevisionToTheActivation(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dl-ready", "web")
	s := uuid.NewString()
	f.progressing(t, env, rev, s, 1)
	f.elapse(t, env.CellID, progressBudget)
	f.observe(t, env.CellID, s, 2)
	f.ready(t, env, rev, s, 2, "web")
	if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionReady || d.Outcome.Terminal() {
		t.Fatalf("progress deadline of a revision the latest status shows Ready = %+v, want ready", d)
	}
	f.ended(t, env, op, "in_flight", 0)
	r := f.request(t, env)
	f.observe(t, env.CellID, s, 3)
	f.ready(t, env, rev, s, 3, "web")
	f.wantDecision(t, env, r, ports.DeliveryDecisionActivated)
	f.ended(t, env, op, "succeeded", 1)
}

// The time of an earlier operation is not the next one's: an operation that ran out its
// budget and was cancelled leaves the next deploy with nothing counted until a status of
// the new operation counts.
func TestProgressDeadlineCountsOnlyTheOperationsOwnTime(t *testing.T) {
	f := newDecisionFixture(t)
	env, first, rev := f.newDeployed(t, "dl-own-time", "web")
	s := uuid.NewString()
	f.progressing(t, env, rev, s, 1)
	f.elapse(t, env.CellID, progressBudget)
	f.progressing(t, env, rev, s, 2)
	if d, err := f.reader.Cancel(asTenant(doutTenant), env.UID, first); err != nil || d.Outcome != ports.DeliveryDecisionCancelled {
		t.Fatalf("cancel the first operation = %+v, %v", d, err)
	}
	second, _ := f.deployed(t, env, "dl-own-time-2", "web")
	f.observe(t, env.CellID, s, 3)
	if d := f.fail(t, env, second); d.Outcome != ports.DeliveryDecisionObservationUnavailable {
		t.Fatalf("progress deadline of the next operation before its own status = %+v, want observation_unavailable", d)
	}
	f.ended(t, env, second, "in_flight", 0)
}

// A pending operation has not started, so no deadline runs for it.
func TestProgressDeadlineFailsNoPendingOperation(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dl-pending", "web")
	s := uuid.NewString()
	f.progressing(t, env, rev, s, 1)
	f.elapse(t, env.CellID, progressBudget)
	f.progressing(t, env, rev, s, 2)
	waiting := uuid.NewString()
	if got := f.requestOp(t, operationRequest(env, ports.DeliveryOperationDeploy, waiting, "dl-pending-2")); got.Outcome != ports.DeliveryRequestPending {
		t.Fatalf("second request = %+v, want pending", got)
	}
	if d := f.fail(t, env, waiting); d.Outcome != ports.DeliveryDecisionSuperseded || d.Revision != 0 {
		t.Fatalf("progress deadline of a pending operation = %+v, want superseded with no revision", d)
	}
	if got, _ := f.operationState(t, env, waiting); got != "pending" {
		t.Fatalf("pending operation is %s after the call, want pending", got)
	}
	f.ended(t, env, op, "in_flight", 0)
}

// spent has the cell count the operation's budget in session s: Progressing, the budget,
// Progressing again.
func (f decisionFixture) spent(t *testing.T, env ports.DeliveryEnvironment, rev int64, s string) {
	t.Helper()
	f.progressing(t, env, rev, s, 1)
	f.elapse(t, env.CellID, progressBudget)
	f.progressing(t, env, rev, s, 2)
}

// Only a status the activation would certify, but for the request, holds the failure off: a
// component outside the revision, a Ready component of another generation or revision, and
// a status of another release than the one acknowledged fail the operation once its budget
// ran out, as the activation would never take them.
func TestProgressDeadlineFailsAStatusTheActivationWouldNotCertify(t *testing.T) {
	cases := map[string]func(env ports.DeliveryEnvironment, rev int64) (string, []ports.DeliveryComponent){
		"a component outside the revision": func(env ports.DeliveryEnvironment, rev int64) (string, []ports.DeliveryComponent) {
			return "uid-1", []ports.DeliveryComponent{component(env, rev, "web", "Ready"), component(env, rev, "ghost", "Ready")}
		},
		"a component of another generation": func(env ports.DeliveryEnvironment, rev int64) (string, []ports.DeliveryComponent) {
			c := component(env, rev, "web", "Ready")
			c.Generation = rev + 5
			return "uid-1", []ports.DeliveryComponent{c}
		},
		"a component of another revision": func(env ports.DeliveryEnvironment, rev int64) (string, []ports.DeliveryComponent) {
			c := component(env, rev, "web", "Ready")
			c.Revision = rev + 5
			return "uid-1", []ports.DeliveryComponent{c}
		},
		"a status of another release": func(env ports.DeliveryEnvironment, rev int64) (string, []ports.DeliveryComponent) {
			return "uid-2", []ports.DeliveryComponent{component(env, rev, "web", "Ready")}
		},
		"a component of another placement epoch": func(env ports.DeliveryEnvironment, rev int64) (string, []ports.DeliveryComponent) {
			c := component(env, rev, "web", "Ready")
			c.Epoch = env.PlacementEpoch + 5
			return "uid-1", []ports.DeliveryComponent{c}
		},
	}
	i := 0
	for name, status := range cases {
		i++
		t.Run(name, func(t *testing.T) {
			f := newDecisionFixture(t)
			env, op, rev := f.newDeployed(t, fmt.Sprintf("dl-uncertified-%d", i), "web")
			s := uuid.NewString()
			f.spent(t, env, rev, s)
			f.observe(t, env.CellID, s, 3)
			uid, cs := status(env, rev)
			f.statusIn(t, env, uid, s, 3, true, cs...)
			if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionFailed {
				t.Fatalf("progress deadline after %s = %+v, want failed", name, d)
			}
			f.ended(t, env, op, "failed", 1)
		})
	}
}

// The status judged is of the cell's current session: a status of a replaced session that
// arrives after the current one's never fails the operation, and never passes for Ready;
// the environment is unobserved until the current session reports again.
func TestProgressDeadlineJudgesOnlyTheCurrentSessionsStatus(t *testing.T) {
	t.Run("a replaced session reports Progressing after a Ready status", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "dl-old-progressing", "web")
		old := uuid.NewString()
		f.progressing(t, env, rev, old, 1)
		cur := uuid.NewString()
		f.spent(t, env, rev, cur)
		f.observe(t, env.CellID, cur, 3)
		f.ready(t, env, rev, cur, 3, "web")
		if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionReady {
			t.Fatalf("progress deadline after the current session's Ready status = %+v, want ready", d)
		}
		f.statusIn(t, env, "uid-1", old, 2, false, component(env, rev, "web", "Progressing"))
		if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionObservationUnavailable {
			t.Fatalf("progress deadline after a replaced session's status = %+v, want observation_unavailable", d)
		}
		f.ended(t, env, op, "in_flight", 0)
	})
	t.Run("a replaced session reports Ready after a Progressing status", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "dl-old-ready", "web")
		old := uuid.NewString()
		f.progressing(t, env, rev, old, 1)
		cur := uuid.NewString()
		f.spent(t, env, rev, cur)
		f.statusIn(t, env, "uid-1", old, 2, true, component(env, rev, "web", "Ready"))
		if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionObservationUnavailable {
			t.Fatalf("progress deadline after a replaced session's Ready status = %+v, want observation_unavailable", d)
		}
		f.ended(t, env, op, "in_flight", 0)
	})
}

// The failure holds the cell's rows while it judges, as the activation does (#1518): a
// report of the cell still uncommitted is waited for and then read.
func TestProgressDeadlineWaitsForAnUncommittedReport(t *testing.T) {
	held := func(t *testing.T, f decisionFixture, env ports.DeliveryEnvironment, op, query string, want ports.DeliveryDecisionOutcome) {
		t.Helper()
		ctx := context.Background()
		tx, holder := f.beginAdmin(t)
		if _, err := tx.Exec(ctx, query, env.CellID, env.UID); err != nil {
			t.Fatal(err)
		}
		done := make(chan ports.DeliveryDecision, 1)
		failed := make(chan error, 1)
		go func() {
			d, err := f.activator.FailOnProgressDeadline(ctx, env.UID, op)
			if err != nil {
				failed <- err
				return
			}
			done <- d
		}()
		f.waitBlockedCount(t, holder, 1)
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-failed:
			t.Fatalf("progress deadline after the report committed: %v", err)
		case d := <-done:
			if d.Outcome != want {
				t.Fatalf("progress deadline after the report committed = %+v, want %s", d, want)
			}
		}
	}
	t.Run("a message that renews the cell", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "dl-held-cell", "web")
		f.spent(t, env, rev, uuid.NewString())
		f.elapse(t, env.CellID, observationTimeout+time.Second)
		held(t, f, env, op, `UPDATE delivery_cell_observations SET seen_at = clock_timestamp(),
			clock_high_water = GREATEST(clock_high_water, clock_timestamp()) WHERE cell_id = $1 AND $2::uuid IS NOT NULL`,
			ports.DeliveryDecisionFailed)
		f.ended(t, env, op, "failed", 1)
	})
	t.Run("a report that the environment could not be observed", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "dl-held-env", "web")
		f.spent(t, env, rev, uuid.NewString())
		held(t, f, env, op, `UPDATE delivery_cell_states SET progress_counted_at = NULL
			WHERE cell_id = $1 AND environment_uid = $2`, ports.DeliveryDecisionObservationUnavailable)
		f.ended(t, env, op, "in_flight", 0)
	})
}

// The cell's clock is the highest instant its row recorded (#1517): a clock of the database
// that is behind it does not keep a silent cell observed.
func TestProgressDeadlineReadsTheCellsClock(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dl-clock", "web")
	f.spent(t, env, rev, uuid.NewString())
	if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_cell_observations
		SET clock_high_water = clock_timestamp() + $2::interval WHERE cell_id = $1`,
		env.CellID, (observationTimeout + 10*time.Second).String()); err != nil {
		t.Fatal(err)
	}
	if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionObservationUnavailable {
		t.Fatalf("progress deadline with the cell's clock past its timeout = %+v, want observation_unavailable", d)
	}
	f.ended(t, env, op, "in_flight", 0)
}

// The failure of the operation in flight hands the environment to the one that waited
// (000113, PendingConfiguration NoDeployLost): the pending deploy starts with its own
// revision and is delivered, not superseded by the failure.
func TestProgressDeadlineStartsThePendingDeploy(t *testing.T) {
	f := newDecisionFixture(t)
	env, first, rev := f.newDeployed(t, "dl-hands-over", "web")
	s := uuid.NewString()
	f.spent(t, env, rev, s)
	waiting := uuid.NewString()
	in := operationRequest(env, ports.DeliveryOperationDeploy, waiting, "dl-hands-over-2")
	in.Snapshot = snapshotOf("dl-hands-over-2", "web")
	if got := f.requestOp(t, in); got.Outcome != ports.DeliveryRequestPending {
		t.Fatalf("second deploy = %+v, want pending", got)
	}
	if d := f.fail(t, env, first); d.Outcome != ports.DeliveryDecisionFailed {
		t.Fatalf("progress deadline of the first deploy = %+v, want failed", d)
	}
	f.ended(t, env, first, "failed", 1)
	if got := f.releaseStatus(t, releaseOf(env, "dl-hands-over")); got != "SYNC_FAILED" {
		t.Fatalf("the release of the deploy that failed is %s, want SYNC_FAILED", got)
	}
	if got, _ := f.operationState(t, env, waiting); got != "in_flight" {
		t.Fatalf("the deploy that waited is %s after the failure, want in_flight", got)
	}
	f.acknowledged(t, env, "uid-2")
	second := f.cellState(t, env).AckedRevision
	if second <= rev {
		t.Fatalf("acknowledged revision %d after the failure, want the waiting deploy's, after %d", second, rev)
	}
	f.observe(t, env.CellID, s, 3)
	r := f.request(t, env)
	if r.OperationID != waiting || r.Revision != second {
		t.Fatalf("certification request = %+v, want the waiting deploy %s at revision %d", r, waiting, second)
	}
	f.observe(t, env.CellID, s, 4)
	cs := []ports.DeliveryComponent{component(env, second, "web", "Ready")}
	f.statusIn(t, env, "uid-2", s, 4, true, cs...)
	f.wantDecision(t, env, r, ports.DeliveryDecisionActivated)
	f.ended(t, env, waiting, "succeeded", 1)
	if got := f.activeRevision(t, env); got == nil || *got != second {
		t.Fatalf("active revision = %v, want the waiting deploy's %d", got, second)
	}
	if got := f.releaseStatus(t, releaseOf(env, "dl-hands-over-2")); got != "ACTIVE" {
		t.Fatalf("the release of the deploy that waited is %s, want ACTIVE", got)
	}
	if got := f.releaseStatus(t, releaseOf(env, "dl-hands-over")); got != "SYNC_FAILED" {
		t.Fatalf("the release of the deploy that failed is %s after the next one, want SYNC_FAILED", got)
	}
}

// The activation certifies a release Ready at its generation, so a status whose components
// are Ready while the release is not holds nothing off.
func TestProgressDeadlineFailsAReleaseThatIsNotReady(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dl-release-not-ready", "web")
	s := uuid.NewString()
	f.spent(t, env, rev, s)
	f.observe(t, env.CellID, s, 3)
	f.statusIn(t, env, "uid-1", s, 3, false, component(env, rev, "web", "Ready"))
	if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionFailed {
		t.Fatalf("progress deadline of a release that is not Ready = %+v, want failed", d)
	}
	f.ended(t, env, op, "failed", 1)
}

// A revision with no component is not Ready for the activation, which needs at least one:
// its Ready release holds the failure off no more than any other status.
func TestProgressDeadlineFailsARevisionWithoutComponents(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dl-no-components")
	s := uuid.NewString()
	f.observe(t, env.CellID, s, 1)
	f.statusIn(t, env, "uid-1", s, 1, true)
	f.elapse(t, env.CellID, progressBudget)
	f.observe(t, env.CellID, s, 2)
	f.statusIn(t, env, "uid-1", s, 2, true)
	if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionFailed || d.Revision != rev {
		t.Fatalf("progress deadline of a revision without components = %+v, want failed", d)
	}
}

// Only the time counted in the cell's current session runs the deadline: a budget spent in
// a replaced session, with the current one's status taken but not counted yet, fails
// nothing.
func TestProgressDeadlineIgnoresTimeCountedInAReplacedSession(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dl-replaced-time", "web")
	f.spent(t, env, rev, uuid.NewString())
	cur := uuid.NewString()
	f.observe(t, env.CellID, cur, 1)
	f.observe(t, env.CellID, cur, 2)
	f.statusIn(t, env, "uid-1", cur, 1, false, component(env, rev, "web", "Progressing"))
	if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionObservationUnavailable {
		t.Fatalf("progress deadline on a replaced session's time = %+v, want observation_unavailable", d)
	}
	f.ended(t, env, op, "in_flight", 0)
}

// The judgement moves the cell's clock forward as every writer of the cell's row does
// (#1517): the instant it judged at is never taken back by a clock that steps back.
func TestProgressDeadlineKeepsTheCellsClock(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dl-keeps-clock", "web")
	f.spent(t, env, rev, uuid.NewString())
	ctx := context.Background()
	// An hour of silence: every instant of the cell's row goes back by an hour.
	f.elapse(t, env.CellID, time.Hour)
	var before time.Time
	if err := f.admin.QueryRow(ctx, `SELECT clock_high_water FROM delivery_cell_observations WHERE cell_id = $1`, env.CellID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionObservationUnavailable {
		t.Fatalf("progress deadline after an hour of silence = %+v, want observation_unavailable", d)
	}
	var after time.Time
	if err := f.admin.QueryRow(ctx, `SELECT clock_high_water FROM delivery_cell_observations WHERE cell_id = $1`, env.CellID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if !after.After(before.Add(59 * time.Minute)) {
		t.Fatalf("the cell's clock is %s after the judgement, want the instant it judged at, after %s", after, before)
	}
}

// The failure ends the operation under READ COMMITTED, as every terminal transition must
// (000113, LD035), even when the worker's sessions default to REPEATABLE READ.
func TestProgressDeadlineFailsUnderReadCommitted(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dl-read-committed", "web")
	isolation := f.recordIsolation(t, "platform_events", "NEW.event_type = 'deploy.failed'")
	f.spent(t, env, rev, uuid.NewString())
	if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionFailed {
		t.Fatalf("progress deadline under a REPEATABLE READ default = %+v, want failed", d)
	}
	if got := isolation(); got != "read committed" {
		t.Fatalf("the failure ran under %q, want read committed", got)
	}
}
