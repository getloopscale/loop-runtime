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

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The delivery deadline, before the cell's acknowledgement (#1481;
// formal/delivery/CellDeadlines.tla DeliveryCount and FailDelivery). The cell's reports
// count it; FailOnDeliveryDeadline ends the operation once it is spent. Each test of a
// guard names the model's mutant it holds the SQL to. Time moves as in
// delivery_cell_observation_test.go: the recorded instants go back (elapse).

const deliveryBudget = 25 * time.Second

type ackDeadlineFixture struct {
	observationFixture
	failer *store.PostgresDeliveryOutbox // the worker pool, with the delivery budget
}

func newAckDeadlineFixture(t *testing.T) ackDeadlineFixture {
	f := newObservationFixture(t)
	settings := store.DeliveryDeadlineSettings{ObservationTimeout: observationTimeout, Progress: progressBudget, Delivery: deliveryBudget}
	f.reader = &store.PostgresDeliveryOutbox{DB: f.request, Deadlines: settings}
	f.agent = &store.PostgresDeliveryOutbox{DB: &db.PgxAdapter{Pool: f.worker}, Deadlines: settings}
	return ackDeadlineFixture{observationFixture: f, failer: f.agent}
}

// pending registers an environment in cell and starts a deploy the cell has not
// acknowledged. It returns the environment and the operation.
func (f ackDeadlineFixture) pending(t *testing.T, name, cell string) (ports.DeliveryEnvironment, string) {
	t.Helper()
	env := f.environment(t, doutTenant, name, cell)
	return env, f.start(t, env, name)
}

func (f ackDeadlineFixture) start(t *testing.T, env ports.DeliveryEnvironment, content string) string {
	t.Helper()
	op := uuid.NewString()
	f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, op, content))
	return op
}

// elapse moves time on by d for cell, the delivery deadline's instants with the rest.
func (f ackDeadlineFixture) elapse(t *testing.T, cell string, d time.Duration) {
	t.Helper()
	f.observationFixture.elapse(t, cell, d)
	if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_acknowledgement_deadlines
		SET counted_at = counted_at - $2::interval WHERE cell_id = $1`, cell, d.String()); err != nil {
		t.Fatalf("elapse the delivery deadlines of %s: %v", cell, err)
	}
}

func (f ackDeadlineFixture) delivery(t *testing.T, env ports.DeliveryEnvironment) ports.DeliveryDeadline {
	t.Helper()
	d, err := f.reader.DeliveryDeadlines(asTenant(doutTenant), env.UID)
	if err != nil {
		t.Fatalf("deadlines of %s: %v", env.UID, err)
	}
	return d.Delivery
}

func (f ackDeadlineFixture) wantDelivery(t *testing.T, env ports.DeliveryEnvironment, want time.Duration, seq int64, decidable bool) {
	t.Helper()
	if d := f.delivery(t, env); !f.consumedIs(d.Consumed, want) || d.LastCountedReportSeq != seq || d.Decidable != decidable || d.Budget != deliveryBudget {
		t.Fatalf("delivery deadline of %s = %+v, want %s consumed (plus at most the test's %s), report %d last counted, decidable %v, budget %s",
			env.UID, d, want, time.Since(f.started), seq, decidable, deliveryBudget)
	}
}

func (f ackDeadlineFixture) fail(t *testing.T, env ports.DeliveryEnvironment, op string, want ports.DeliveryDecisionOutcome) ports.DeliveryDecision {
	t.Helper()
	d, err := f.failer.FailOnDeliveryDeadline(context.Background(), env.UID, op)
	if err != nil {
		t.Fatalf("fail %s on its delivery deadline: %v", op, err)
	}
	if d.Outcome != want || d.OperationID != op {
		t.Fatalf("fail %s on its delivery deadline = %+v, want %s", op, d, want)
	}
	return d
}

// CellDeadlines -without-delivery-count-unacked and -without-delivery-accumulation: each
// report the session takes adds the time since the one before, and nothing counts once the
// cell acknowledged the command.
func TestTheDeliveryDeadlineCountsObservedTimeUntilTheAcknowledgement(t *testing.T) {
	f := newAckDeadlineFixture(t)
	env, _ := f.pending(t, "ackdl-counts", "cell-0")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.wantDelivery(t, env, 0, 1, true)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 2)
	f.wantDelivery(t, env, 10*time.Second, 2, true)
	f.elapse(t, "cell-0", 5*time.Second)
	f.observe(t, "cell-0", s, 3)
	f.wantDelivery(t, env, 15*time.Second, 3, true)
	f.acknowledged(t, env, "uid-1")
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 4)
	f.wantDelivery(t, env, 15*time.Second, 3, false)
}

// CellDeadlines -without-delivery-issue: a report the cell took before the command was
// recorded counts nothing for it; the first one after is the reference.
func TestTheDeliveryDeadlineCountsNoTimeBeforeTheCommand(t *testing.T) {
	f := newAckDeadlineFixture(t)
	env := f.environment(t, doutTenant, "ackdl-issue", "cell-0")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.elapse(t, "cell-0", 10*time.Second)
	op := f.start(t, env, "ackdl-issue")
	f.fail(t, env, op, ports.DeliveryDecisionObservationUnavailable)
	f.observe(t, "cell-0", s, 2)
	f.wantDelivery(t, env, 0, 2, true)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 3)
	f.wantDelivery(t, env, 10*time.Second, 3, true)
}

// CellDeadlines -without-delivery-session and -without-delivery-new-reference: the first
// report after an interruption, a silence past the timeout or a new session of the agent,
// is a new reference, with no credit for the gap; what was counted before stays.
func TestTheDeliveryDeadlineGivesNoCreditAcrossAnInterruption(t *testing.T) {
	f := newAckDeadlineFixture(t)
	env, _ := f.pending(t, "ackdl-gap", "cell-0")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 2)
	f.elapse(t, "cell-0", observationTimeout+10*time.Second)
	f.wantDelivery(t, env, 10*time.Second, 2, false)
	f.observe(t, "cell-0", s, 3)
	f.wantDelivery(t, env, 10*time.Second, 3, true)
	f.elapse(t, "cell-0", 5*time.Second)
	next := uuid.NewString()
	f.observe(t, "cell-0", next, 1)
	f.wantDelivery(t, env, 10*time.Second, 1, true)
	f.elapse(t, "cell-0", 5*time.Second)
	f.observe(t, "cell-0", next, 2)
	f.wantDelivery(t, env, 15*time.Second, 2, true)
}

// CellDeadlines -without-delivery-seq: the session's latest report again, or an older one,
// counts nothing.
func TestTheDeliveryDeadlineCountsAReportOnce(t *testing.T) {
	f := newAckDeadlineFixture(t)
	env, _ := f.pending(t, "ackdl-once", "cell-0")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 3)
	f.wantDelivery(t, env, 10*time.Second, 3, true)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 3)
	f.observe(t, "cell-0", s, 2)
	f.wantDelivery(t, env, 10*time.Second, 3, true)
}

// CellDeadlines -without-delivery-spent and -without-delivery-ack-open: the operation fails
// only once the time counted reaches the budget, with DELIVERY_TIMEOUT and one deploy.failed,
// and its command leaves delivery, so no claim acknowledges it after the failure.
func TestAnOperationFailsByItsDeliveryDeadlineOnceItIsSpent(t *testing.T) {
	f := newAckDeadlineFixture(t)
	env, op := f.pending(t, "ackdl-spent", "cell-0")
	claimed := f.claim(t, "cell-0")
	if len(claimed) != 1 {
		t.Fatalf("claim = %+v, want the operation's command", claimed)
	}
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.elapse(t, "cell-0", deliveryBudget-5*time.Second)
	f.observe(t, "cell-0", s, 2)
	f.fail(t, env, op, ports.DeliveryDecisionWithinDeadline)
	if state, _ := f.operationState(t, env, op); state != "in_flight" {
		t.Fatalf("operation within its deadline is %s", state)
	}
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 3)
	d := f.fail(t, env, op, ports.DeliveryDecisionFailed)
	if !d.Outcome.Terminal() || !strings.Contains(d.Reason, "did not acknowledge") {
		t.Fatalf("failure = %+v, want a terminal that names the deadline", d)
	}
	if state, code := f.operationState(t, env, op); state != "failed" || code != "DELIVERY_TIMEOUT" {
		t.Fatalf("operation = %s %s, want failed DELIVERY_TIMEOUT", state, code)
	}
	evs := f.events(t, env, op)
	if len(evs) != 1 || evs[0].Type != "deploy.failed" || evs[0].Payload["reason_code"] != "DELIVERY_TIMEOUT" {
		t.Fatalf("events = %+v, want one deploy.failed with DELIVERY_TIMEOUT", evs)
	}
	// The deploy's release fails with it (migration 000114), by way of PENDING.
	var release string
	if err := f.admin.QueryRow(context.Background(), `SELECT status FROM releases WHERE id = $1`,
		releaseOf(env, "ackdl-spent")).Scan(&release); err != nil || release != "SYNC_FAILED" {
		t.Fatalf("release after the failure = %q, %v; want SYNC_FAILED", release, err)
	}
	if c := f.commandState(t, env, claimed[0].ID); c.State != ports.DeliveryCommandFailed {
		t.Fatalf("command after the failure = %+v, want failed", c)
	}
	if err := f.dispatch.Acknowledge(context.Background(), ackOf(claimed[0], "uid-1", claimed[0].Revision)); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
		t.Fatalf("acknowledgement after the failure: %v, want ErrDeliveryClaimNotCurrent", err)
	}
	f.fail(t, env, op, ports.DeliveryDecisionStale)
	if len(f.events(t, env, op)) != 1 {
		t.Fatal("a second failure wrote another event")
	}
	f.start(t, env, "ackdl-spent-next")
}

// CellDeadlines -without-delivery-observed: no failure while the cell is unknown, even with
// the deadline spent; the next report of a new session lets it be decided again.
func TestNoDeliveryFailureWhileTheCellIsUnknown(t *testing.T) {
	f := newAckDeadlineFixture(t)
	env, op := f.pending(t, "ackdl-unknown", "cell-0")
	f.fail(t, env, op, ports.DeliveryDecisionObservationUnavailable)
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.elapse(t, "cell-0", deliveryBudget+time.Second)
	f.observe(t, "cell-0", s, 2)
	f.elapse(t, "cell-0", observationTimeout+time.Second)
	f.fail(t, env, op, ports.DeliveryDecisionObservationUnavailable)
	if state, _ := f.operationState(t, env, op); state != "in_flight" {
		t.Fatalf("operation decided while the cell was unknown: %s", state)
	}
	f.observe(t, "cell-0", uuid.NewString(), 1)
	f.fail(t, env, op, ports.DeliveryDecisionFailed)
}

// CellDeadlines -without-delivery-unacked: once the cell acknowledged the command the
// delivery deadline decides nothing, however much it counted.
func TestNoDeliveryFailureAfterTheAcknowledgement(t *testing.T) {
	f := newAckDeadlineFixture(t)
	env, op := f.pending(t, "ackdl-acked", "cell-0")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.elapse(t, "cell-0", deliveryBudget+time.Second)
	f.observe(t, "cell-0", s, 2)
	f.acknowledged(t, env, "uid-1")
	f.fail(t, env, op, ports.DeliveryDecisionAcknowledged)
	if state, _ := f.operationState(t, env, op); state != "in_flight" {
		t.Fatalf("operation after the acknowledgement is %s", state)
	}
}

// A command the agent gave up on, or that a diverged read-back blocked, is never
// acknowledged, so its operation still ends by the delivery deadline. The command keeps the
// state and the error the agent gave it.
func TestTheDeliveryDeadlineEndsAnOperationWhoseCommandTheAgentGaveUpOn(t *testing.T) {
	for name, tc := range map[string]struct {
		end  func(f ackDeadlineFixture, c ports.ClaimedDeliveryCommand) error
		want ports.DeliveryCommandState
	}{
		"failed by the agent": {func(f ackDeadlineFixture, c ports.ClaimedDeliveryCommand) error {
			return f.dispatch.Fail(context.Background(), claimOf(c), "the cell refused the release")
		}, ports.DeliveryCommandFailed},
		"blocked by a diverged read-back": {func(f ackDeadlineFixture, c ports.ClaimedDeliveryCommand) error {
			ack := ackOf(c, "uid-1", c.Revision)
			ack.SnapshotDigest = store.SnapshotDigest([]byte("other manifests"))
			if err := f.dispatch.Acknowledge(context.Background(), ack); !errors.Is(err, ports.ErrDeliveryDigestDiverged) {
				return fmt.Errorf("diverged acknowledgement: %v, want ErrDeliveryDigestDiverged", err)
			}
			return nil
		}, ports.DeliveryCommandBlocked},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAckDeadlineFixture(t)
			env, op := f.pending(t, "ackdl-gave-up", "cell-0")
			claimed := f.claim(t, "cell-0")
			if len(claimed) != 1 {
				t.Fatalf("claim = %+v, want the operation's command", claimed)
			}
			if err := tc.end(f, claimed[0]); err != nil {
				t.Fatal(err)
			}
			before := f.commandState(t, env, claimed[0].ID)
			if before.State != tc.want {
				t.Fatalf("command = %+v, want %s", before, tc.want)
			}
			s := uuid.NewString()
			f.observe(t, "cell-0", s, 1)
			f.elapse(t, "cell-0", deliveryBudget+time.Second)
			f.observe(t, "cell-0", s, 2)
			f.fail(t, env, op, ports.DeliveryDecisionFailed)
			if state, code := f.operationState(t, env, op); state != "failed" || code != "DELIVERY_TIMEOUT" {
				t.Fatalf("operation = %s %s, want failed DELIVERY_TIMEOUT", state, code)
			}
			if c := f.commandState(t, env, claimed[0].ID); c.State != before.State || c.LastError != before.LastError {
				t.Fatalf("command after the failure = %+v, want it as the agent left it, %+v", c, before)
			}
			f.start(t, env, "ackdl-gave-up-next")
		})
	}
}

// An acknowledgement whose status shows the whole revision Ready never becomes a delivery
// timeout, however much of the budget went by before it: the failure answers acknowledged
// and the operation stays for its activation.
func TestAnAcknowledgedRevisionReportedReadyNeverTimesOutOnDelivery(t *testing.T) {
	f := newAckDeadlineFixture(t)
	env := f.environment(t, doutTenant, "ackdl-ready", "cell-0")
	op := uuid.NewString()
	in := operationRequest(env, ports.DeliveryOperationDeploy, op, "ackdl-ready")
	in.Snapshot = snapshotOf("ackdl-ready", "web")
	rev := f.beginOp(t, in).Revision
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.elapse(t, "cell-0", deliveryBudget-time.Second)
	f.observe(t, "cell-0", s, 2)
	f.acknowledged(t, env, "uid-1")
	f.elapse(t, "cell-0", 2*time.Second)
	decisionFixture{observationFixture: f.observationFixture, activator: f.failer}.ready(t, env, rev, s, 3, "web")
	f.elapse(t, "cell-0", deliveryBudget)
	f.observe(t, "cell-0", s, 4)
	f.fail(t, env, op, ports.DeliveryDecisionAcknowledged)
	if state, _ := f.operationState(t, env, op); state != "in_flight" {
		t.Fatalf("operation of a revision acknowledged and Ready is %s after the delivery deadline", state)
	}
	if d := f.delivery(t, env); d.Expired {
		t.Fatalf("delivery deadline of %s after the acknowledgement = %+v, want not expired", env.UID, d)
	}
}

// CellDeadlines -without-delivery-current-op and -without-delivery-count-open: the next
// operation's deadline starts from nothing, and an operation that ended counts no more.
func TestTheDeliveryDeadlineStartsAgainForTheNextOperation(t *testing.T) {
	f := newAckDeadlineFixture(t)
	env, first := f.pending(t, "ackdl-next", "cell-0")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.elapse(t, "cell-0", deliveryBudget+time.Second)
	f.observe(t, "cell-0", s, 2)
	if _, err := f.reader.Cancel(asTenant(doutTenant), env.UID, first); err != nil {
		t.Fatalf("cancel %s: %v", first, err)
	}
	f.fail(t, env, first, ports.DeliveryDecisionStale)
	second := f.start(t, env, "ackdl-next-2")
	f.wantDelivery(t, env, 0, 0, false)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 3)
	f.wantDelivery(t, env, 0, 3, true)
	f.fail(t, env, second, ports.DeliveryDecisionWithinDeadline)
	var consumed time.Duration
	var micros int64
	if err := f.admin.QueryRow(context.Background(), `SELECT (EXTRACT(EPOCH FROM consumed) * 1000000)::bigint
		FROM delivery_acknowledgement_deadlines WHERE environment_uid = $1 AND operation_id = $2`, env.UID, first).Scan(&micros); err != nil {
		t.Fatal(err)
	}
	consumed = time.Duration(micros) * time.Microsecond
	if !f.consumedIs(consumed, deliveryBudget+time.Second) {
		t.Fatalf("the cancelled operation's deadline moved to %s after it ended", consumed)
	}
}

// CellDeadlines -without-delivery-per-cell: a cell down holds no other cell back.
func TestACellDownHoldsNoOtherCellsDeliveryDeadlineBack(t *testing.T) {
	f := newAckDeadlineFixture(t)
	up, upOp := f.pending(t, "ackdl-up", "cell-0")
	down, downOp := f.pending(t, "ackdl-down", "cell-1")
	s0, s1 := uuid.NewString(), uuid.NewString()
	f.observe(t, "cell-0", s0, 1)
	f.observe(t, "cell-1", s1, 1)
	f.elapse(t, "cell-1", observationTimeout+time.Second)
	f.elapse(t, "cell-0", deliveryBudget+time.Second)
	f.observe(t, "cell-0", s0, 2)
	f.fail(t, down, downOp, ports.DeliveryDecisionObservationUnavailable)
	f.fail(t, up, upOp, ports.DeliveryDecisionFailed)
	f.wantDelivery(t, down, 0, 1, false)
}

// The environment recovering from a restore decides nothing, and the budget is the one the
// database takes.
func TestTheDeliveryDeadlineFailureRefusesWhatTheDecisionsRefuse(t *testing.T) {
	f := newAckDeadlineFixture(t)
	env, op := f.pending(t, "ackdl-refuse", "cell-0")
	ctx := context.Background()
	for _, budget := range []string{"0", "-1", "86401"} {
		_, err := f.worker.Exec(ctx, `SELECT * FROM delivery_fail_on_delivery_deadline($1, $2, `+budget+`)`, env.UID, op)
		if pgCode(err) != "LD006" {
			t.Errorf("budget %s: %v, want LD006", budget, err)
		}
	}
	if _, err := f.failer.FailOnDeliveryDeadline(ctx, env.UID, uuid.NewString()); !errors.Is(err, ports.ErrDeliveryOperationNotInFlight) {
		t.Fatalf("failure of an unknown operation: %v, want ErrDeliveryOperationNotInFlight", err)
	}
	if _, err := f.admin.Exec(ctx, `UPDATE delivery_environments SET recovery_mode = 'recovering' WHERE environment_uid = $1`, env.UID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.failer.FailOnDeliveryDeadline(ctx, env.UID, op); !errors.Is(err, ports.ErrDeliveryEnvironmentRecovering) {
		t.Fatalf("failure while recovering: %v, want ErrDeliveryEnvironmentRecovering", err)
	}
}

// Only the functions write the deadlines: no serving role writes the table, and the API's
// role cannot end an operation by the deadline.
func TestTheDeliveryDeadlineIsWrittenOnlyByTheFunctions(t *testing.T) {
	f := newAckDeadlineFixture(t)
	env, op := f.pending(t, "ackdl-roles", "cell-0")
	f.observe(t, "cell-0", uuid.NewString(), 1)
	statements := []string{
		`INSERT INTO delivery_acknowledgement_deadlines (environment_uid, operation_id, tenant_id, cell_id, counted_session, counted_seq, counted_at) SELECT environment_uid, operation_id, tenant_id, 'cell-1', 1, 1, now() FROM delivery_operations WHERE environment_uid = $1`,
		`UPDATE delivery_acknowledgement_deadlines SET consumed = interval '1 day' WHERE environment_uid = $1`,
		`DELETE FROM delivery_acknowledgement_deadlines WHERE environment_uid = $1`,
		`SELECT delivery_count_acknowledgement_deadlines('cell-0', 1, 99, now() + interval '1 day') WHERE $1::uuid IS NOT NULL`,
	}
	run := map[string]func(string, ...any) error{
		"loop_runtime_api": func(q string, args ...any) error {
			_, err := f.request.Exec(asTenant(doutTenant), q, args...)
			return err
		},
		"loop_runtime_worker": func(q string, args ...any) error {
			_, err := f.worker.Exec(context.Background(), q, args...)
			return err
		},
	}
	for role, exec := range run {
		for _, q := range statements {
			if err := exec(q, env.UID); err == nil || !strings.Contains(err.Error(), "permission denied") {
				t.Errorf("%s ran %q: %v, want permission denied", role, q, err)
			}
		}
	}
	if err := run["loop_runtime_api"](`SELECT * FROM delivery_fail_on_delivery_deadline($1, $2, 1)`, env.UID, op); err == nil ||
		!strings.Contains(err.Error(), "permission denied") {
		t.Errorf("loop_runtime_api failed an operation by the deadline: %v, want permission denied", err)
	}
	f.wantDelivery(t, env, 0, 1, true)
}

// The failure is a terminal transition, which migration 000113 refuses outside READ
// COMMITTED: it runs in a worker transaction of its own under READ COMMITTED even when the
// worker's sessions default to REPEATABLE READ.
func TestTheDeliveryDeadlineFailureRunsUnderReadCommitted(t *testing.T) {
	f := newAckDeadlineFixture(t)
	env, op := f.pending(t, "ackdl-isolation", "cell-0")
	f.claim(t, "cell-0")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.elapse(t, "cell-0", deliveryBudget+time.Second)
	f.observe(t, "cell-0", s, 2)
	ctx := context.Background()
	if _, err := f.admin.Exec(ctx, `ALTER ROLE loop_runtime_worker SET default_transaction_isolation = 'repeatable read'`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := f.admin.Exec(context.Background(), `ALTER ROLE loop_runtime_worker RESET default_transaction_isolation`); err != nil {
			t.Errorf("reset the worker's isolation: %v", err)
		}
	})
	// The connections opened before the role changed keep the old default.
	f.worker.Reset()
	var def string
	if err := f.worker.QueryRow(ctx, `SHOW default_transaction_isolation`).Scan(&def); err != nil || def != "repeatable read" {
		t.Fatalf("the worker's default isolation = %q, %v; want repeatable read", def, err)
	}
	f.fail(t, env, op, ports.DeliveryDecisionFailed)
	if state, code := f.operationState(t, env, op); state != "failed" || code != "DELIVERY_TIMEOUT" {
		t.Fatalf("operation = %s %s, want failed DELIVERY_TIMEOUT", state, code)
	}
}
