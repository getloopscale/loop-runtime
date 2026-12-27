// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The decision that ends a delivery operation (migration 000107;
// formal/delivery/ActivationDecision.tla). Each test of a guard names the model's mutant
// it holds the SQL to. The activator is the worker pool; the cancellation is scoped to the
// tenant, on the request pool. Time moves as in delivery_cell_observation_test.go: the
// recorded instants of the cell and of its requests go back (elapse, age).

type decisionFixture struct {
	observationFixture
	activator *store.PostgresDeliveryOutbox // the worker pool, with the test's budgets
}

func newDecisionFixture(t *testing.T) decisionFixture {
	f := newObservationFixture(t)
	return decisionFixture{observationFixture: f, activator: f.agent}
}

// snapshotOf is a revision snapshot of version 1 whose component roots are components,
// with a routes root that is not a component.
func snapshotOf(content string, components ...string) []byte {
	roots := []map[string]any{{"name": "routes", "unit": "routes", "content": content, "refersTo": []string{}}}
	for _, c := range components {
		roots = append(roots, map[string]any{"name": c, "unit": "component", "content": content, "refersTo": []string{}})
	}
	b, err := json.Marshal(map[string]any{"schemaVersion": 1, "roots": roots, "objects": []any{}})
	if err != nil {
		panic(err)
	}
	return b
}

// deployed starts a deploy of the environment whose revision declares components, and
// has the cell acknowledge it as uid-1. It returns the operation and its revision.
func (f decisionFixture) deployed(t *testing.T, env ports.DeliveryEnvironment, content string, components ...string) (string, int64) {
	t.Helper()
	op := uuid.NewString()
	in := operationRequest(env, ports.DeliveryOperationDeploy, op, content)
	in.Snapshot = snapshotOf(content, components...)
	rev := f.beginOp(t, in)
	f.acknowledged(t, env, "uid-1")
	return op, rev.Revision
}

// newDeployed registers an environment in cell-0 and deploys it with components.
func (f decisionFixture) newDeployed(t *testing.T, name string, components ...string) (ports.DeliveryEnvironment, string, int64) {
	t.Helper()
	env := f.environment(t, doutTenant, name, "cell-0")
	op, rev := f.deployed(t, env, name, components...)
	return env, op, rev
}

// component is the observation of one component for the environment's revision.
func component(env ports.DeliveryEnvironment, revision int64, name, state string) ports.DeliveryComponent {
	return ports.DeliveryComponent{Name: name, Role: "server-direct", Epoch: env.PlacementEpoch, Revision: revision,
		Generation: revision, State: state, Reason: "Observed"}
}

// statusIn reports, in report seq of session, the release uid of the revision, Ready as
// ready, with components, at the version the cell reads now. It returns whether the
// outbox took it.
func (f decisionFixture) statusIn(t *testing.T, env ports.DeliveryEnvironment, uid, session string, seq int64, ready bool, components ...ports.DeliveryComponent) bool {
	t.Helper()
	rev := f.cellState(t, env).AckedRevision
	st := f.status(t, env, uid, f.version(t, env), rev, ready)
	st.SessionID, st.ReportSeq, st.Components = session, seq, components
	changed, err := f.agent.ReportStatus(context.Background(), st)
	if err != nil {
		t.Fatalf("status of %s in report %d of session %s: %v", env.UID, seq, session, err)
	}
	return changed
}

// ready reports every component of names Ready, in report seq of session.
func (f decisionFixture) ready(t *testing.T, env ports.DeliveryEnvironment, revision int64, session string, seq int64, names ...string) {
	t.Helper()
	var cs []ports.DeliveryComponent
	for _, n := range names {
		cs = append(cs, component(env, revision, n, "Ready"))
	}
	f.statusIn(t, env, "uid-1", session, seq, true, cs...)
}

func (f decisionFixture) request(t *testing.T, env ports.DeliveryEnvironment) ports.DeliveryCertificationRequest {
	t.Helper()
	r, err := f.activator.RequestCertification(context.Background(), env.UID)
	if err != nil {
		t.Fatalf("certification request of %s: %v", env.UID, err)
	}
	return r
}

func (f decisionFixture) decide(t *testing.T, env ports.DeliveryEnvironment, r ports.DeliveryCertificationRequest) ports.DeliveryDecision {
	t.Helper()
	d, err := f.activator.Activate(context.Background(), env.UID, r.ID)
	if err != nil {
		t.Fatalf("decision on %s: %v", r.ID, err)
	}
	return d
}

func (f decisionFixture) wantDecision(t *testing.T, env ports.DeliveryEnvironment, r ports.DeliveryCertificationRequest, want ports.DeliveryDecisionOutcome) ports.DeliveryDecision {
	t.Helper()
	d := f.decide(t, env, r)
	if d.Outcome != want {
		t.Fatalf("decision on request %s = %+v, want %s", r.ID, d, want)
	}
	return d
}

// age moves the environment's requests d into the past.
func (f decisionFixture) age(t *testing.T, env ports.DeliveryEnvironment, d time.Duration) {
	t.Helper()
	if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_certification_requests
		SET issued_at = issued_at - $2::interval, valid_until = valid_until - $2::interval WHERE environment_uid = $1`,
		env.UID, d.String()); err != nil {
		t.Fatal(err)
	}
}

// ended wants the operation in the state given, with as many terminal events.
func (f decisionFixture) ended(t *testing.T, env ports.DeliveryEnvironment, op, state string, events int) {
	t.Helper()
	if got, _ := f.operationState(t, env, op); got != state {
		t.Fatalf("operation %s is %s, want %s", op, got, state)
	}
	if got := f.events(t, env, op); len(got) != events {
		t.Fatalf("operation %s has %d events, want %d", op, len(got), events)
	}
}

// A revision whose every component the cell reports Ready, in a status read after the
// request and in the session of the request, is activated: the ACTIVE pointer moves and
// the operation ends with its one terminal event.
func TestACertifiedRevisionActivates(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dec-certified", "web", "worker")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	r := f.request(t, env)
	if !r.Issued || r.OperationID != op || r.Revision != rev || !r.ValidUntil.After(r.IssuedAt) {
		t.Fatalf("request = %+v, want a new one for operation %s revision %d", r, op, rev)
	}
	f.ready(t, env, rev, s, 1, "web", "worker")
	d := f.wantDecision(t, env, r, ports.DeliveryDecisionActivated)
	if d.OperationID != op || d.Revision != rev {
		t.Fatalf("decision = %+v, want operation %s revision %d", d, op, rev)
	}
	if got := f.activeRevision(t, env); got == nil || *got != rev {
		t.Fatalf("active revision = %v, want %d", got, rev)
	}
	f.ended(t, env, op, "succeeded", 1)
	var closed bool
	if err := f.admin.QueryRow(context.Background(), `SELECT closed_at IS NOT NULL FROM delivery_certification_requests
		WHERE request_id = $1`, r.ID).Scan(&closed); err != nil || !closed {
		t.Fatalf("request closed %v, %v; want closed by the activation", closed, err)
	}
}

// A status Ready for the revision, then one with a component not Ready before the
// decision: the decision reads the latest, a negative observation.
func TestTheLatestStatusDecides(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dec-latest", "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	r := f.request(t, env)
	f.ready(t, env, rev, s, 1, "web")
	f.observe(t, "cell-0", s, 2)
	f.statusIn(t, env, "uid-1", s, 2, true, component(env, rev, "web", "Stalled"))
	f.wantDecision(t, env, r, ports.DeliveryDecisionNegative)
	f.ended(t, env, op, "in_flight", 0)
}

// The environment's latest word in the session decides whether it is observed: an
// unavailable report after a status Ready leaves it unobserved until a status of the
// operation counts again; a status not counted in the session, or counted for an earlier
// operation, does not observe it either.
func TestAnEnvironmentTheCellCouldNotObserveActivatesNothing(t *testing.T) {
	t.Run("an unavailable report after the status", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "dec-unobservable", "web")
		s := uuid.NewString()
		f.observe(t, "cell-0", s, 1)
		r := f.request(t, env)
		f.ready(t, env, rev, s, 1, "web")
		f.observe(t, "cell-0", s, 2)
		if err := f.unavailableFor(env, s, 2, ports.DeliveryObservationReleaseMissing); err != nil {
			t.Fatalf("unavailable report: %v", err)
		}
		f.wantDecision(t, env, r, ports.DeliveryDecisionObservationUnavailable)
		f.ended(t, env, op, "in_flight", 0)
		// A status of the next report counts again, and it certifies.
		f.observe(t, "cell-0", s, 3)
		f.ready(t, env, rev, s, 3, "web")
		f.wantDecision(t, env, r, ports.DeliveryDecisionActivated)
	})
	t.Run("a status counted in an earlier session", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "dec-counted-earlier", "web")
		s := uuid.NewString()
		f.observe(t, "cell-0", s, 1)
		f.ready(t, env, rev, s, 1, "web")
		f.elapse(t, "cell-0", observationTimeout+time.Second)
		// The next observation session opens at report 2 and the cell reports report 3;
		// a status naming report 2 is of the session but counts in no report.
		f.observe(t, "cell-0", s, 2)
		f.observe(t, "cell-0", s, 3)
		r := f.request(t, env)
		f.statusIn(t, env, "uid-1", s, 2, true, component(env, rev, "web", "Ready"))
		f.wantDecision(t, env, r, ports.DeliveryDecisionObservationUnavailable)
		f.ended(t, env, op, "in_flight", 0)
	})
	t.Run("a status counted for an earlier operation", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, first, rev := f.newDeployed(t, "dec-counted-other", "web")
		s := uuid.NewString()
		f.observe(t, "cell-0", s, 1)
		f.ready(t, env, rev, s, 1, "web")
		if d, err := f.reader.Cancel(asTenant(doutTenant), env.UID, first); err != nil || d.Outcome != ports.DeliveryDecisionCancelled {
			t.Fatalf("cancel %s = %+v, %v", first, d, err)
		}
		second, rev2 := f.deployed(t, env, "dec-counted-other-2", "web")
		f.observe(t, "cell-0", s, 2)
		r := f.request(t, env)
		// Of the session, naming report 1: it counts in no report.
		f.ready(t, env, rev2, s, 1, "web")
		f.wantDecision(t, env, r, ports.DeliveryDecisionObservationUnavailable)
		f.ended(t, env, second, "in_flight", 0)
	})
}

// The outbox runs a request and a decision only on the worker pool, in a statement the
// database commits: a caller's transaction is refused.
func TestARequestAndADecisionRefuseACallersTransaction(t *testing.T) {
	f := newDecisionFixture(t)
	env, _, _ := f.newDeployed(t, "dec-callers-tx", "web")
	f.observe(t, "cell-0", uuid.NewString(), 1)
	ctx := context.Background()
	r := f.request(t, env)
	for what, call := range map[string]func(*store.PostgresDeliveryOutbox) error{
		"a request": func(o *store.PostgresDeliveryOutbox) error {
			_, err := o.RequestCertification(ctx, env.UID)
			return err
		},
		"a decision": func(o *store.PostgresDeliveryOutbox) error { _, err := o.Activate(ctx, env.UID, r.ID); return err },
	} {
		caller, _ := f.beginWorker(t)
		err := call(&store.PostgresDeliveryOutbox{DB: &db.PgxTxAdapter{Tx: caller}})
		_ = caller.Rollback(ctx)
		if err == nil || !strings.Contains(err.Error(), "runs only on the worker pool") {
			t.Fatalf("%s in a caller's transaction: %v, want a refusal", what, err)
		}
	}
}

// A cancellation before the acknowledgement takes the revision's command off the cell's
// queue: a claim taken before cannot acknowledge it, and no claim after gets it.
func TestACancelledRevisionIsNotDelivered(t *testing.T) {
	for _, when := range []string{"claimed before", "not claimed"} {
		t.Run(when, func(t *testing.T) {
			f := newDecisionFixture(t)
			env := f.environment(t, doutTenant, "dec-cancel-pending", "cell-0")
			op := uuid.NewString()
			in := operationRequest(env, ports.DeliveryOperationDeploy, op, "dec-cancel-pending")
			in.Snapshot = snapshotOf("dec-cancel-pending", "web")
			f.beginOp(t, in)
			var held []ports.ClaimedDeliveryCommand
			if when == "claimed before" {
				held = f.claim(t, env.CellID)
				if len(held) != 1 {
					t.Fatalf("claim = %+v, want one command", held)
				}
			}
			if d, err := f.reader.Cancel(asTenant(doutTenant), env.UID, op); err != nil || d.Outcome != ports.DeliveryDecisionCancelled {
				t.Fatalf("cancel = %+v, %v", d, err)
			}
			if got := f.claim(t, env.CellID); len(got) != 0 {
				t.Fatalf("claim after the cancellation = %+v, want none", got)
			}
			if len(held) == 1 {
				if err := f.dispatch.Acknowledge(context.Background(), ackOf(held[0], "uid-1", held[0].Revision)); !errors.Is(err, ports.ErrDeliveryClaimNotCurrent) {
					t.Fatalf("acknowledge after the cancellation: %v, want ErrDeliveryClaimNotCurrent", err)
				}
			}
			f.ended(t, env, op, "cancelled", 1)
		})
	}
}

// A revision recorded without an operation of 000106 ends by its settlement: no request is
// issued for it.
func TestARevisionWithoutAnOperationGetsNoRequest(t *testing.T) {
	f := newDecisionFixture(t)
	env := f.environment(t, doutTenant, "dec-settled-kind", "cell-0")
	in := deliveryRequest(doutTenant, env, uuid.NewString(), "dec-settled-kind")
	in.Snapshot = snapshotOf("dec-settled-kind", "web")
	f.record(t, doutTenant, in)
	f.acknowledged(t, env, "uid-1")
	f.observe(t, "cell-0", uuid.NewString(), 1)
	v := f.version(t, env)
	if _, err := f.activator.RequestCertification(context.Background(), env.UID); !errors.Is(err, ports.ErrDeliveryOperationNotInFlight) {
		t.Fatalf("request for a revision without an operation: %v, want ErrDeliveryOperationNotInFlight", err)
	}
	if got := f.version(t, env); got != v {
		t.Fatalf("version after the refused request = %d, want %d", got, v)
	}
}

// A cell's first report still uncommitted is not seen: the request answers that the cell is
// not observed, and the next one, after the report commits, is issued.
func TestARequestBeforeTheCellsFirstReportCommitsAsksAgain(t *testing.T) {
	f := newDecisionFixture(t)
	env, _, _ := f.newDeployed(t, "dec-first-report", "web")
	ctx := context.Background()
	held, _ := f.beginWorker(t)
	if _, err := held.Exec(ctx, `SELECT delivery_observe_cell('cell-0', $1, 1, 30)`, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.activator.RequestCertification(ctx, env.UID); !errors.Is(err, ports.ErrDeliveryObservationUnavailable) {
		t.Fatalf("request during the first report: %v, want ErrDeliveryObservationUnavailable", err)
	}
	if err := held.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if r := f.request(t, env); !r.Issued {
		t.Fatalf("request after the first report committed = %+v, want issued", r)
	}
}

// Every writer of the cell's row keeps the cell's clock: whichever of them is the first to
// see a loss, a step back of the clock after it does not make the cell observed again.
func TestEveryWriterOfTheCellKeepsItsClock(t *testing.T) {
	for _, writer := range []string{"a request", "a status", "an unavailable report"} {
		t.Run(writer, func(t *testing.T) {
			f := newDecisionFixture(t)
			env, _, rev := f.newDeployed(t, "dec-writer-clock", "web")
			s := uuid.NewString()
			f.observe(t, "cell-0", s, 1)
			f.elapse(t, "cell-0", observationTimeout+time.Second)
			switch writer {
			case "a request":
				if _, err := f.activator.RequestCertification(context.Background(), env.UID); !errors.Is(err, ports.ErrDeliveryObservationUnavailable) {
					t.Fatalf("request after the loss: %v", err)
				}
			case "a status":
				f.statusIn(t, env, "uid-1", s, 1, true, component(env, rev, "web", "Ready"))
			case "an unavailable report":
				if err := f.unavailableFor(env, s, 1, ports.DeliveryObservationReadFailed); err != nil {
					t.Fatalf("unavailable report after the loss: %v", err)
				}
			}
			f.elapse(t, "cell-0", -10*time.Second)
			if o, err := f.reader.CellObservation(context.Background(), "cell-0"); err != nil || o.State != ports.CellObservationUnknown {
				t.Fatalf("observation after the step = %+v, %v; want unknown", o, err)
			}
		})
	}
}

// ActivationDecision -without-validity: a request past its validity, by the cell's clock
// in the database, activates nothing.
func TestAnExpiredRequestActivatesNothing(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dec-expired", "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	r := f.request(t, env)
	f.ready(t, env, rev, s, 1, "web")
	f.age(t, env, ports.DefaultCertificationValidity+time.Second)
	f.wantDecision(t, env, r, ports.DeliveryDecisionExpired)
	f.ended(t, env, op, "in_flight", 0)
}

// ActivationDecision -without-session: a request of a session the cell's observation
// replaced activates nothing, and neither does a status of the replaced session.
func TestARequestOfAnEndedSessionActivatesNothing(t *testing.T) {
	t.Run("the request", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "dec-session-request", "web")
		first := uuid.NewString()
		f.observe(t, "cell-0", first, 1)
		r := f.request(t, env)
		next := uuid.NewString()
		f.observe(t, "cell-0", next, 1)
		f.ready(t, env, rev, next, 1, "web")
		f.wantDecision(t, env, r, ports.DeliveryDecisionSuperseded)
		f.ended(t, env, op, "in_flight", 0)
	})
	t.Run("the status", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "dec-session-status", "web")
		first := uuid.NewString()
		f.observe(t, "cell-0", first, 1)
		next := uuid.NewString()
		f.observe(t, "cell-0", next, 1)
		r := f.request(t, env)
		// A status naming a report of the replaced session.
		f.ready(t, env, rev, first, 1, "web")
		f.wantDecision(t, env, r, ports.DeliveryDecisionSuperseded)
		f.ended(t, env, op, "in_flight", 0)
		// The same content in the current session is taken again, and it certifies.
		f.ready(t, env, rev, next, 1, "web")
		f.wantDecision(t, env, r, ports.DeliveryDecisionActivated)
	})
	t.Run("a status of a session silence ended", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "dec-session-silence", "web")
		s := uuid.NewString()
		f.observe(t, "cell-0", s, 1)
		f.elapse(t, "cell-0", observationTimeout+time.Second)
		// The same session ID's next observation session opens at report 2.
		f.observe(t, "cell-0", s, 2)
		r := f.request(t, env)
		f.ready(t, env, rev, s, 1, "web")
		f.wantDecision(t, env, r, ports.DeliveryDecisionSuperseded)
		f.ended(t, env, op, "in_flight", 0)
	})
	t.Run("a status of a report not yet opened", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "dec-session-ahead", "web")
		s := uuid.NewString()
		f.observe(t, "cell-0", s, 1)
		r := f.request(t, env)
		f.ready(t, env, rev, s, 2, "web")
		f.wantDecision(t, env, r, ports.DeliveryDecisionSuperseded)
		f.ended(t, env, op, "in_flight", 0)
	})
}

// ActivationDecision -without-intent: a request of an operation that ended, while another
// is in flight, activates nothing.
func TestARequestOfAnEarlierIntentActivatesNothing(t *testing.T) {
	f := newDecisionFixture(t)
	env, first, rev := f.newDeployed(t, "dec-intent", "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	r := f.request(t, env)
	if d, err := f.reader.Cancel(asTenant(doutTenant), env.UID, first); err != nil || d.Outcome != ports.DeliveryDecisionCancelled {
		t.Fatalf("cancel %s = %+v, %v", first, d, err)
	}
	second, rev2 := f.deployed(t, env, "dec-intent-2", "web")
	f.ready(t, env, rev2, s, 1, "web")
	d := f.wantDecision(t, env, r, ports.DeliveryDecisionSuperseded)
	if d.OperationID != first || d.Revision != rev {
		t.Fatalf("decision = %+v, want the request's operation %s", d, first)
	}
	f.ended(t, env, second, "in_flight", 0)
}

// ActivationDecision -without-fresh: a status accepted from a version before the request
// certifies nothing. The same content read again after the request is taken again, and it
// certifies.
func TestAStatusAcceptedBeforeTheRequestCertifiesNothing(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dec-fresh", "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	if d := f.wantDecision(t, env, f.request(t, env), ports.DeliveryDecisionNotReady); d.Reason != "no status of the revision" {
		t.Fatalf("decision with no status = %+v", d)
	}
	f.ready(t, env, rev, s, 1, "web")
	f.age(t, env, ports.DefaultCertificationValidity+time.Second)
	r := f.request(t, env)
	d := f.wantDecision(t, env, r, ports.DeliveryDecisionNotReady)
	if d.Reason == "" {
		t.Fatalf("decision = %+v, want the reason", d)
	}
	if !f.statusIn(t, env, "uid-1", s, 1, true, component(env, rev, "web", "Ready")) {
		t.Fatal("the same status read after the request was not taken again")
	}
	if f.statusIn(t, env, "uid-1", s, 1, true, component(env, rev, "web", "Ready")) {
		t.Fatal("the same status at the version it was taken from was taken a third time")
	}
	f.wantDecision(t, env, r, ports.DeliveryDecisionActivated)
	f.ended(t, env, op, "succeeded", 1)
}

// ActivationDecision Request moves the version: a status the cell read before the request
// is stale when it arrives after it, and certifies nothing.
func TestAStatusReadBeforeTheRequestCertifiesNothing(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dec-read-before", "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	st := f.status(t, env, "uid-1", f.version(t, env), rev, true)
	st.SessionID, st.ReportSeq, st.Components = s, 1, []ports.DeliveryComponent{component(env, rev, "web", "Ready")}
	r := f.request(t, env)
	if _, err := f.agent.ReportStatus(context.Background(), st); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("a status read before the request: %v, want ErrDeliveryStatusStale", err)
	}
	f.wantDecision(t, env, r, ports.DeliveryDecisionNotReady)
	f.ended(t, env, op, "in_flight", 0)
}

// A request of one environment takes no status of another again.
func TestARequestTakesAgainOnlyItsEnvironmentsStatus(t *testing.T) {
	f := newDecisionFixture(t)
	a, _, revA := f.newDeployed(t, "dec-own-a", "web")
	b, _, revB := f.newDeployed(t, "dec-own-b", "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.ready(t, a, revA, s, 1, "web")
	f.ready(t, b, revB, s, 1, "web")
	f.request(t, b)
	if f.statusIn(t, a, "uid-1", s, 1, true, component(a, revA, "web", "Ready")) {
		t.Fatal("the same status of an environment was taken again for another environment's request")
	}
}

// ActivationDecision -without-components: a component of the revision left out, reported
// for another intent, or a component the revision does not declare, certifies nothing,
// and a component reported not Ready is a negative observation.
func TestAStatusWithoutARequiredComponentCertifiesNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		ready  bool
		comps  func(env ports.DeliveryEnvironment, rev int64) []ports.DeliveryComponent
		want   ports.DeliveryDecisionOutcome
		behind bool // the release observed at the generation before its own
	}{
		"a component left out": {true, func(env ports.DeliveryEnvironment, rev int64) []ports.DeliveryComponent {
			return []ports.DeliveryComponent{component(env, rev, "web", "Ready")}
		}, ports.DeliveryDecisionNotReady, false},
		"a component not Ready": {true, func(env ports.DeliveryEnvironment, rev int64) []ports.DeliveryComponent {
			return []ports.DeliveryComponent{component(env, rev, "web", "Ready"), component(env, rev, "worker", "Progressing")}
		}, ports.DeliveryDecisionNegative, false},
		"a component not Ready and one left out": {true, func(env ports.DeliveryEnvironment, rev int64) []ports.DeliveryComponent {
			return []ports.DeliveryComponent{component(env, rev, "worker", "Stalled")}
		}, ports.DeliveryDecisionNegative, false},
		"a component of another revision": {true, func(env ports.DeliveryEnvironment, rev int64) []ports.DeliveryComponent {
			old := component(env, rev, "worker", "Ready")
			old.Revision = rev + 1
			return []ports.DeliveryComponent{component(env, rev, "web", "Ready"), old}
		}, ports.DeliveryDecisionNotReady, false},
		"a component of another generation": {true, func(env ports.DeliveryEnvironment, rev int64) []ports.DeliveryComponent {
			old := component(env, rev, "worker", "Ready")
			old.Generation = rev + 1
			return []ports.DeliveryComponent{component(env, rev, "web", "Ready"), old}
		}, ports.DeliveryDecisionNotReady, false},
		"a component of another epoch": {true, func(env ports.DeliveryEnvironment, rev int64) []ports.DeliveryComponent {
			old := component(env, rev, "worker", "Ready")
			old.Epoch = env.PlacementEpoch + 1
			return []ports.DeliveryComponent{component(env, rev, "web", "Ready"), old}
		}, ports.DeliveryDecisionNotReady, false},
		"a not Ready component of another revision": {true, func(env ports.DeliveryEnvironment, rev int64) []ports.DeliveryComponent {
			old := component(env, rev, "worker", "Stalled")
			old.Revision = rev + 1
			return []ports.DeliveryComponent{component(env, rev, "web", "Ready"), old}
		}, ports.DeliveryDecisionNotReady, false},
		"a not Ready component of another generation": {true, func(env ports.DeliveryEnvironment, rev int64) []ports.DeliveryComponent {
			old := component(env, rev, "worker", "Stalled")
			old.Generation = rev + 1
			return []ports.DeliveryComponent{component(env, rev, "web", "Ready"), old}
		}, ports.DeliveryDecisionNotReady, false},
		"a not Ready component of another epoch": {true, func(env ports.DeliveryEnvironment, rev int64) []ports.DeliveryComponent {
			old := component(env, rev, "worker", "Stalled")
			old.Epoch = env.PlacementEpoch + 1
			return []ports.DeliveryComponent{component(env, rev, "web", "Ready"), old}
		}, ports.DeliveryDecisionNotReady, false},
		"the release behind its generation": {true, func(env ports.DeliveryEnvironment, rev int64) []ports.DeliveryComponent {
			return []ports.DeliveryComponent{component(env, rev, "web", "Ready"), component(env, rev, "worker", "Ready")}
		}, ports.DeliveryDecisionNotReady, true},
		"a not Ready component the revision does not declare": {true, func(env ports.DeliveryEnvironment, rev int64) []ports.DeliveryComponent {
			return []ports.DeliveryComponent{component(env, rev, "web", "Ready"), component(env, rev, "worker", "Ready"), component(env, rev, "extra", "Stalled")}
		}, ports.DeliveryDecisionNotReady, false},
		"a component the revision does not declare": {true, func(env ports.DeliveryEnvironment, rev int64) []ports.DeliveryComponent {
			return []ports.DeliveryComponent{component(env, rev, "web", "Ready"), component(env, rev, "worker", "Ready"), component(env, rev, "extra", "Ready")}
		}, ports.DeliveryDecisionNotReady, false},
		"the release not Ready": {false, func(env ports.DeliveryEnvironment, rev int64) []ports.DeliveryComponent {
			return []ports.DeliveryComponent{component(env, rev, "web", "Ready"), component(env, rev, "worker", "Ready")}
		}, ports.DeliveryDecisionNotReady, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDecisionFixture(t)
			env, op, rev := f.newDeployed(t, "dec-components", "web", "worker")
			s := uuid.NewString()
			f.observe(t, "cell-0", s, 1)
			r := f.request(t, env)
			st := f.status(t, env, "uid-1", f.version(t, env), rev, tc.ready)
			st.SessionID, st.ReportSeq, st.Components = s, 1, tc.comps(env, rev)
			if tc.behind {
				st.ObservedGeneration = st.Generation - 1
			}
			f.report(t, st)
			f.wantDecision(t, env, r, tc.want)
			f.ended(t, env, op, "in_flight", 0)
		})
	}
	t.Run("a revision without components", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, _ := f.newDeployed(t, "dec-no-components")
		s := uuid.NewString()
		f.observe(t, "cell-0", s, 1)
		r := f.request(t, env)
		f.statusIn(t, env, "uid-1", s, 1, true)
		f.wantDecision(t, env, r, ports.DeliveryDecisionNotReady)
		f.ended(t, env, op, "in_flight", 0)
	})
}

// A status of another release than the one the acknowledgement read back certifies
// nothing.
func TestAStatusOfAnotherReleaseCertifiesNothing(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dec-uid", "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	r := f.request(t, env)
	f.statusIn(t, env, "uid-2", s, 1, true, component(env, rev, "web", "Ready"))
	f.wantDecision(t, env, r, ports.DeliveryDecisionNotReady)
	f.ended(t, env, op, "in_flight", 0)
}

// ActivationDecision -without-in-flight: once the operation ended, the decision and the
// cancellation answer stale and record no second terminal.
func TestADecisionOnAnEndedOperationChangesNothing(t *testing.T) {
	t.Run("after the activation", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "dec-ended-active", "web")
		s := uuid.NewString()
		f.observe(t, "cell-0", s, 1)
		r := f.request(t, env)
		f.ready(t, env, rev, s, 1, "web")
		f.wantDecision(t, env, r, ports.DeliveryDecisionActivated)
		f.wantDecision(t, env, r, ports.DeliveryDecisionStale)
		if d, err := f.reader.Cancel(asTenant(doutTenant), env.UID, op); err != nil || d.Outcome != ports.DeliveryDecisionStale {
			t.Fatalf("cancel after the activation = %+v, %v; want stale", d, err)
		}
		f.ended(t, env, op, "succeeded", 1)
	})
	t.Run("after the cancellation", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "dec-ended-cancel", "web")
		s := uuid.NewString()
		f.observe(t, "cell-0", s, 1)
		r := f.request(t, env)
		f.ready(t, env, rev, s, 1, "web")
		d, err := f.reader.Cancel(asTenant(doutTenant), env.UID, op)
		if err != nil || d.Outcome != ports.DeliveryDecisionCancelled || d.OperationID != op || d.Revision != rev {
			t.Fatalf("cancel = %+v, %v; want cancelled", d, err)
		}
		f.wantDecision(t, env, r, ports.DeliveryDecisionStale)
		if d, err := f.reader.Cancel(asTenant(doutTenant), env.UID, op); err != nil || d.Outcome != ports.DeliveryDecisionStale {
			t.Fatalf("cancel again = %+v, %v; want stale", d, err)
		}
		if got := f.activeRevision(t, env); got != nil {
			t.Fatalf("active revision after the cancellation = %d, want none", *got)
		}
		f.ended(t, env, op, "cancelled", 1)
	})
}

// ActivationDecision -without-atomic-terminal: the activation and the operation's terminal
// commit together. A terminal that fails leaves no ACTIVE pointer, the operation in
// flight and the request open, and the decision taken again then activates.
func TestActivationAndItsTerminalCommitTogether(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dec-atomic", "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	r := f.request(t, env)
	f.ready(t, env, rev, s, 1, "web")
	ctx := context.Background()
	for _, q := range []string{
		`CREATE FUNCTION pg_temp_refuse_terminal() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'terminal refused by the test' USING ERRCODE = 'P0001'; END $$`,
		`CREATE TRIGGER refuse_terminal BEFORE INSERT ON platform_events FOR EACH ROW
			WHEN (NEW.idempotency_key LIKE 'delivery/' || '` + env.UID + `' || '/%') EXECUTE FUNCTION pg_temp_refuse_terminal()`,
	} {
		if _, err := f.admin.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	dropped := false
	drop := func() {
		if dropped {
			return
		}
		dropped = true
		for _, q := range []string{`DROP TRIGGER IF EXISTS refuse_terminal ON platform_events`, `DROP FUNCTION IF EXISTS pg_temp_refuse_terminal()`} {
			if _, err := f.admin.Exec(ctx, q); err != nil {
				t.Errorf("%s: %v", q, err)
			}
		}
	}
	t.Cleanup(drop)
	if d, err := f.activator.Activate(ctx, env.UID, r.ID); err == nil {
		t.Fatalf("decision with the terminal refused = %+v, want an error", d)
	}
	if got := f.activeRevision(t, env); got != nil {
		t.Fatalf("active revision after a failed terminal = %d, want none", *got)
	}
	var closed bool
	if err := f.admin.QueryRow(ctx, `SELECT closed_at IS NOT NULL FROM delivery_certification_requests WHERE request_id = $1`, r.ID).Scan(&closed); err != nil || closed {
		t.Fatalf("request closed %v, %v; want open", closed, err)
	}
	f.ended(t, env, op, "in_flight", 0)
	drop()
	f.wantDecision(t, env, r, ports.DeliveryDecisionActivated)
	f.ended(t, env, op, "succeeded", 1)
}

// ActivationDecision Request: a request still current, of the operation and the session,
// open and within its validity, is returned again and moves nothing. One that expired, or
// of a replaced session, gives way to a new one.
func TestARequestStillCurrentIsReturnedAgain(t *testing.T) {
	f := newDecisionFixture(t)
	env, _, _ := f.newDeployed(t, "dec-current", "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	r := f.request(t, env)
	v := f.version(t, env)
	again := f.request(t, env)
	if again.ID != r.ID || again.Issued || f.version(t, env) != v {
		t.Fatalf("request again = %+v at version %d, want %s returned with version %d unchanged", again, f.version(t, env), r.ID, v)
	}
	f.age(t, env, ports.DefaultCertificationValidity+time.Second)
	expired := f.request(t, env)
	if expired.ID == r.ID || !expired.Issued || f.version(t, env) <= v {
		t.Fatalf("request after the expiry = %+v at version %d, want a new one above version %d", expired, f.version(t, env), v)
	}
	s2 := uuid.NewString()
	f.observe(t, "cell-0", s2, 1)
	next := f.request(t, env)
	if next.ID == expired.ID || !next.Issued {
		t.Fatalf("request in the next session = %+v, want a new one", next)
	}
	if d, err := f.reader.Cancel(asTenant(doutTenant), env.UID, next.OperationID); err != nil || d.Outcome != ports.DeliveryDecisionCancelled {
		t.Fatalf("cancel = %+v, %v", d, err)
	}
	op2, _ := f.deployed(t, env, "dec-current-2", "web")
	if other := f.request(t, env); other.ID == next.ID || !other.Issued || other.OperationID != op2 {
		t.Fatalf("request of the next operation = %+v, want a new one for %s", other, op2)
	}
}

// A certification is valid for more than 0 and at most 300 seconds.
func TestACertificationIsValidForAtMostFiveMinutes(t *testing.T) {
	f := newDecisionFixture(t)
	env, _, _ := f.newDeployed(t, "dec-validity", "web")
	f.observe(t, "cell-0", uuid.NewString(), 1)
	with := func(d time.Duration) *store.PostgresDeliveryOutbox {
		return &store.PostgresDeliveryOutbox{DB: f.activator.DB, Deadlines: store.DeliveryDeadlineSettings{
			ObservationTimeout: observationTimeout, Progress: progressBudget, CertificationValidity: d},
			Announcer: f.activator.Announcer}
	}
	if _, err := with(301*time.Second).RequestCertification(context.Background(), env.UID); !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
		t.Fatalf("a validity of 301s: %v, want ErrDeliveryInvalidRequest", err)
	}
	r, err := with(300*time.Second).RequestCertification(context.Background(), env.UID)
	if err != nil || r.ValidUntil.Sub(r.IssuedAt) != 300*time.Second {
		t.Fatalf("a validity of 300s = %+v, %v", r, err)
	}
}

// No request without an operation in flight, the operation's acknowledgement, or the cell
// observed; no decision while the cell is not observed.
func TestARequestNeedsTheOperationTheAcknowledgementAndTheCell(t *testing.T) {
	f := newDecisionFixture(t)
	ctx := context.Background()
	idle := f.environment(t, doutTenant, "dec-idle", "cell-0")
	if _, err := f.activator.RequestCertification(ctx, idle.UID); !errors.Is(err, ports.ErrDeliveryOperationNotInFlight) {
		t.Fatalf("request without an operation: %v, want ErrDeliveryOperationNotInFlight", err)
	}
	// The environment's earlier operation acknowledged, the next one not yet.
	earlier := f.environment(t, doutTenant, "dec-next-pending", "cell-1")
	first, _ := f.deployed(t, earlier, "dec-next-pending", "web")
	if d, err := f.reader.Cancel(asTenant(doutTenant), earlier.UID, first); err != nil || d.Outcome != ports.DeliveryDecisionCancelled {
		t.Fatalf("cancel %s = %+v, %v", first, d, err)
	}
	next := operationRequest(earlier, ports.DeliveryOperationDeploy, uuid.NewString(), "dec-next-pending-2")
	next.Snapshot = snapshotOf("dec-next-pending-2", "web")
	f.beginOp(t, next)
	f.observe(t, "cell-1", uuid.NewString(), 1)
	if _, err := f.activator.RequestCertification(ctx, earlier.UID); !errors.Is(err, ports.ErrDeliveryNotAcknowledged) {
		t.Fatalf("request before the next acknowledgement: %v, want ErrDeliveryNotAcknowledged", err)
	}
	pending := f.environment(t, doutTenant, "dec-pending", "cell-1")
	in := operationRequest(pending, ports.DeliveryOperationDeploy, uuid.NewString(), "dec-pending")
	in.Snapshot = snapshotOf("dec-pending", "web")
	f.beginOp(t, in)
	if _, err := f.activator.RequestCertification(ctx, pending.UID); !errors.Is(err, ports.ErrDeliveryNotAcknowledged) {
		t.Fatalf("request before the acknowledgement: %v, want ErrDeliveryNotAcknowledged", err)
	}
	env, _, rev := f.newDeployed(t, "dec-unobserved", "web")
	if _, err := f.activator.RequestCertification(ctx, env.UID); !errors.Is(err, ports.ErrDeliveryObservationUnavailable) {
		t.Fatalf("request of a cell that never reported: %v, want ErrDeliveryObservationUnavailable", err)
	}
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	r := f.request(t, env)
	f.ready(t, env, rev, s, 1, "web")
	f.elapse(t, "cell-0", observationTimeout+time.Second)
	f.wantDecision(t, env, r, ports.DeliveryDecisionObservationUnavailable)
	if _, err := f.activator.RequestCertification(ctx, env.UID); !errors.Is(err, ports.ErrDeliveryObservationUnavailable) {
		t.Fatalf("request of a cell gone silent: %v, want ErrDeliveryObservationUnavailable", err)
	}
	if _, err := f.activator.Activate(ctx, env.UID, uuid.NewString()); !errors.Is(err, ports.ErrDeliveryCertificationRequestUnknown) {
		t.Fatalf("decision on an unknown request: %v, want ErrDeliveryCertificationRequestUnknown", err)
	}
	if _, err := f.activator.Activate(ctx, idle.UID, r.ID); !errors.Is(err, ports.ErrDeliveryCertificationRequestUnknown) {
		t.Fatalf("decision on another environment's request: %v, want ErrDeliveryCertificationRequestUnknown", err)
	}
}

// No request, decision or cancellation while the environment recovers from a restore.
func TestNoDecisionWhileTheEnvironmentRecovers(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dec-recovering", "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	r := f.request(t, env)
	f.ready(t, env, rev, s, 1, "web")
	ctx := context.Background()
	if _, err := f.admin.Exec(ctx, `UPDATE delivery_environments SET recovery_mode = 'recovering' WHERE environment_uid = $1`, env.UID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.activator.RequestCertification(ctx, env.UID); !errors.Is(err, ports.ErrDeliveryEnvironmentRecovering) {
		t.Fatalf("request while recovering: %v, want ErrDeliveryEnvironmentRecovering", err)
	}
	if _, err := f.activator.Activate(ctx, env.UID, r.ID); !errors.Is(err, ports.ErrDeliveryEnvironmentRecovering) {
		t.Fatalf("decision while recovering: %v, want ErrDeliveryEnvironmentRecovering", err)
	}
	if _, err := f.reader.Cancel(asTenant(doutTenant), env.UID, op); !errors.Is(err, ports.ErrDeliveryEnvironmentRecovering) {
		t.Fatalf("cancellation while recovering: %v, want ErrDeliveryEnvironmentRecovering", err)
	}
	f.ended(t, env, op, "in_flight", 0)
}

// The cancellation is scoped to the tenant: another tenant's environment is unknown.
func TestACancellationIsTheTenants(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, _ := f.newDeployed(t, "dec-cancel-tenant", "web")
	if _, err := f.reader.Cancel(asTenant(doutOther), env.UID, op); !errors.Is(err, ports.ErrDeliveryEnvironmentNotFound) {
		t.Fatalf("cancel from another tenant: %v, want ErrDeliveryEnvironmentNotFound", err)
	}
	f.ended(t, env, op, "in_flight", 0)
	defer func() {
		// Nor does another tenant learn how the operation ended, on the request pool or on
		// the worker pool, which no row security scopes.
		for _, pool := range []*store.PostgresDeliveryOutbox{f.reader, f.activator} {
			if _, err := pool.Cancel(asTenant(doutOther), env.UID, op); !errors.Is(err, ports.ErrDeliveryEnvironmentNotFound) {
				t.Errorf("cancel from another tenant after the cancellation: %v, want ErrDeliveryEnvironmentNotFound", err)
			}
		}
	}()
	if _, err := f.reader.Cancel(asTenant(doutTenant), env.UID, uuid.NewString()); !errors.Is(err, ports.ErrDeliveryOperationNotInFlight) {
		t.Fatalf("cancel of an unknown operation: %v, want ErrDeliveryOperationNotInFlight", err)
	}
	d, err := f.reader.Cancel(asTenant(doutTenant), env.UID, op)
	if err != nil || d.Outcome != ports.DeliveryDecisionCancelled {
		t.Fatalf("cancel = %+v, %v", d, err)
	}
	state, code := f.operationState(t, env, op)
	if state != "cancelled" || code != "CANCELLED_BY_USER" {
		t.Fatalf("operation %s %s, want cancelled CANCELLED_BY_USER", state, code)
	}
	if ev := f.events(t, env, op); len(ev) != 1 || ev[0].Type != "deploy.cancelled" {
		t.Fatalf("events = %+v, want one deploy.cancelled", ev)
	}
}

// #1518: the decision holds the cell's row while it judges the observation. A message of
// the cell still uncommitted is waited for: once it commits the cell is observed, and the
// decision does not read the older committed instant around it.
func TestADecisionWaitsForAnUncommittedMessage(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dec-uncommitted", "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	r := f.request(t, env)
	f.ready(t, env, rev, s, 1, "web")
	f.elapse(t, "cell-0", observationTimeout+time.Second)
	ctx := context.Background()
	// A message of the cell, still uncommitted: the owner renews the cell's row as a
	// report does, in a transaction the test holds.
	held, holder := f.beginAdmin(t)
	if _, err := held.Exec(ctx, `UPDATE delivery_cell_observations SET seen_at = clock_timestamp(),
		clock_high_water = GREATEST(clock_high_water, clock_timestamp()) WHERE cell_id = 'cell-0'`); err != nil {
		t.Fatal(err)
	}
	done := make(chan ports.DeliveryDecision, 1)
	failed := make(chan error, 1)
	go func() {
		d, err := f.activator.Activate(ctx, env.UID, r.ID)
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
		t.Fatalf("decision: %v", err)
	case d := <-done:
		if d.Outcome != ports.DeliveryDecisionActivated {
			t.Fatalf("decision after the message committed = %+v, want activated", d)
		}
	}
	f.ended(t, env, op, "succeeded", 1)
}

// #1518 for the request: a message of the cell still uncommitted is waited for, and the
// request is issued once it commits.
func TestARequestWaitsForAnUncommittedMessage(t *testing.T) {
	f := newDecisionFixture(t)
	env, _, _ := f.newDeployed(t, "dec-uncommitted-request", "web")
	f.observe(t, "cell-0", uuid.NewString(), 1)
	f.elapse(t, "cell-0", observationTimeout+time.Second)
	ctx := context.Background()
	held, holder := f.beginAdmin(t)
	if _, err := held.Exec(ctx, `UPDATE delivery_cell_observations SET seen_at = clock_timestamp(),
		clock_high_water = GREATEST(clock_high_water, clock_timestamp()) WHERE cell_id = 'cell-0'`); err != nil {
		t.Fatal(err)
	}
	type result struct {
		r   ports.DeliveryCertificationRequest
		err error
	}
	done := make(chan result, 1)
	go func() {
		r, err := f.activator.RequestCertification(ctx, env.UID)
		done <- result{r, err}
	}()
	f.waitBlockedCount(t, holder, 1)
	if err := held.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if res := <-done; res.err != nil || !res.r.Issued {
		t.Fatalf("request after the message committed = %+v, %v; want issued", res.r, res.err)
	}
}

// #1517: a step back of the database's clock does not shorten a silence the decision
// saw. The cell's clock is the highest instant its row recorded, and no message of the
// report the cell went silent after renews the cell, a status or an unavailable report.
func TestALossTheDecisionSawStaysALoss(t *testing.T) {
	for _, message := range []string{"no message", "a status", "an unavailable report"} {
		t.Run(message, func(t *testing.T) {
			f := newDecisionFixture(t)
			env, op, rev := f.newDeployed(t, "dec-clock-loss", "web")
			s := uuid.NewString()
			f.observe(t, "cell-0", s, 1)
			r := f.request(t, env)
			if message == "no message" {
				// A status counted before the loss: only the clock keeps the deadline from
				// being decidable after the step.
				f.ready(t, env, rev, s, 1, "web")
			}
			f.elapse(t, "cell-0", observationTimeout+time.Second)
			f.wantDecision(t, env, r, ports.DeliveryDecisionObservationUnavailable)
			// The clock steps back 10 seconds: every instant the cell's row recorded is 10
			// seconds ahead of it.
			f.elapse(t, "cell-0", -10*time.Second)
			f.wantDecision(t, env, r, ports.DeliveryDecisionObservationUnavailable)
			if _, err := f.activator.RequestCertification(context.Background(), env.UID); !errors.Is(err, ports.ErrDeliveryObservationUnavailable) {
				t.Fatalf("request after the step: %v, want ErrDeliveryObservationUnavailable", err)
			}
			switch message {
			case "a status":
				f.statusIn(t, env, "uid-1", s, 1, true, component(env, rev, "web", "Ready"))
			case "an unavailable report":
				if err := f.unavailableFor(env, s, 1, ports.DeliveryObservationReadFailed); err != nil {
					t.Fatalf("unavailable report after the step: %v", err)
				}
			}
			if o, err := f.reader.CellObservation(context.Background(), "cell-0"); err != nil || o.State != ports.CellObservationUnknown {
				t.Fatalf("observation after the step = %+v, %v; want unknown", o, err)
			}
			dl, err := f.reader.DeliveryDeadlines(asTenant(doutTenant), env.UID)
			if err != nil || dl.Progress.Decidable || !dl.Observation.Expired || dl.Observation.Consumed <= observationTimeout {
				t.Fatalf("deadlines after the step = %+v, %v; want the observation expired and nothing decidable", dl, err)
			}
			f.wantDecision(t, env, r, ports.DeliveryDecisionObservationUnavailable)
			if outcome, err := f.agent.ObserveCell(context.Background(), ports.CellReport{CellID: "cell-0", SessionID: s, ReportSeq: 2}); err != nil || outcome != ports.CellReportOpened {
				t.Fatalf("the next report after the step: %s, %v; want it to open the next session", outcome, err)
			}
			f.ended(t, env, op, "in_flight", 0)
		})
	}
}

// The decision takes the environment's row before the cell's state and the cell's row. A
// start of the environment's next operation waits for it on the environment's row, and a
// report of the same cell on the cell's state: no deadlock when they go on.
func TestTheDecisionAndTheCellsWritersNeverDeadlock(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dec-locks", "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	r := f.request(t, env)
	f.ready(t, env, rev, s, 1, "web")
	ctx := context.Background()
	// The cell's row held, as by a message still uncommitted.
	held, holder := f.beginAdmin(t)
	if _, err := held.Exec(ctx, `SELECT 1 FROM delivery_cell_observations WHERE cell_id = 'cell-0' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	type result struct {
		what string
		err  error
	}
	results := make(chan result, 3)
	go func() {
		d, err := f.activator.Activate(ctx, env.UID, r.ID)
		if err == nil && d.Outcome != ports.DeliveryDecisionActivated {
			err = fmt.Errorf("decision %+v", d)
		}
		results <- result{"decision", err}
	}()
	decision := f.waitBehind(t, "delivery_decide(", holder)
	// The next operation's start waits for the decision's hold on the environment's row.
	next := f.withRelease(t, operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "dec-locks-next"))
	next.Snapshot = snapshotOf("dec-locks-next", "web")
	go func() {
		tx, _ := f.begin(t, doutTenant)
		_, err := f.outbox.BeginOperation(asTenant(doutTenant), tx, next)
		if err == nil {
			err = tx.Tx.Commit(asTenant(doutTenant))
		} else {
			_ = tx.Tx.Rollback(context.Background())
		}
		results <- result{"start", err}
	}()
	// A report of the cell waits for the decision's hold on the cell's state.
	go func() {
		st := f.status(t, env, "uid-1", f.version(t, env), rev, true)
		st.SessionID, st.ReportSeq = s, 1
		st.Components = []ports.DeliveryComponent{component(env, rev, "web", "Stalled")}
		_, err := f.agent.ReportStatus(ctx, st)
		if errors.Is(err, ports.ErrDeliveryStatusStale) {
			err = nil
		}
		results <- result{"report", err}
	}()
	// The start and the report behind the decision, which waits behind the holder.
	f.waitBehind(t, "delivery_begin_operation(", decision)
	f.waitBehind(t, "delivery_report_status(", decision)
	if err := held.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if res := <-results; res.err != nil {
			t.Fatalf("%s: %v", res.what, res.err)
		}
	}
	f.ended(t, env, op, "succeeded", 1)
}

// The rollback of 000107 takes the decision away and gives the cell's functions their
// 000105 bodies back, and 000107 applies again after it.
func TestTheDecisionRollbackRestoresTheCellsFunctions(t *testing.T) {
	f := newDecisionFixture(t)
	ctx := context.Background()
	tx, err := f.owner(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	exec := func(what, sql string) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	cellFunctions := []string{"delivery_observe_cell", "delivery_report_status", "delivery_report_unobservable"}
	body := func(name string) string {
		t.Helper()
		var src string
		if err := tx.QueryRow(ctx, `SELECT prosrc FROM pg_proc WHERE proname = $1`, name).Scan(&src); err != nil {
			t.Fatalf("body of %s: %v", name, err)
		}
		return src
	}
	exec("roll back 000107", migrationStatements(t, "000107_delivery_decision.down.sql"))
	earlier := migrationStatements(t, "000105_delivery_cell_observation.up.sql")
	for _, name := range cellFunctions {
		start := strings.Index(earlier, "CREATE FUNCTION "+name+"(")
		if start < 0 {
			t.Fatalf("000105 does not create %s", name)
		}
		open := strings.Index(earlier[start:], "AS $$") + start + len("AS $$")
		end := strings.Index(earlier[open:], "$$;") + open
		if got := body(name); got != earlier[open:end] {
			t.Fatalf("%s after the rollback is not 000105's", name)
		}
	}
	for _, q := range []string{
		`SELECT count(*) FROM pg_proc WHERE proname IN ('delivery_decide', 'delivery_request_certification', 'delivery_cancel', 'delivery_required_components')`,
		`SELECT count(*) FROM pg_class WHERE relname = 'delivery_certification_requests'`,
		`SELECT count(*) FROM pg_attribute WHERE attname IN ('clock_high_water', 'status_session') AND NOT attisdropped
			AND attrelid IN ('delivery_cell_observations'::regclass, 'delivery_cell_states'::regclass)`,
	} {
		var n int
		if err := tx.QueryRow(ctx, q).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s after the rollback = %d, %v; want 0", q, n, err)
		}
	}
	exec("000107 again after its rollback", migrationStatements(t, "000107_delivery_decision.up.sql"))
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_proc WHERE proname = 'delivery_decide'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("delivery_decide after 000107 again = %d, %v", n, err)
	}
}

// A status the cell overtook, of a report before the one last counted in the session,
// replaces nothing: a Ready read before a status that counted not Ready does not certify.
func TestAStatusTheCellOvertookReplacesNothing(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dec-overtaken", "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	r := f.request(t, env)
	negative := []ports.DeliveryComponent{component(env, rev, "web", "Stalled")}
	f.statusIn(t, env, "uid-1", s, 1, false, negative...)
	f.observe(t, "cell-0", s, 2)
	late := f.status(t, env, "uid-1", f.version(t, env), rev, true)
	late.SessionID, late.ReportSeq, late.Components = s, 2, []ports.DeliveryComponent{component(env, rev, "web", "Ready")}
	f.observe(t, "cell-0", s, 3)
	// The same negative content in report 3: unchanged, and counted.
	if f.statusIn(t, env, "uid-1", s, 3, false, negative...) {
		t.Fatal("the same status in the next report was taken again")
	}
	if _, err := f.agent.ReportStatus(context.Background(), late); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("the overtaken status of report 2: %v, want ErrDeliveryStatusStale", err)
	}
	f.wantDecision(t, env, r, ports.DeliveryDecisionNegative)
	f.ended(t, env, op, "in_flight", 0)
}

// A worker learns a status version only from delivery_status_versions, a call of its own:
// in the transaction of a status or a request it reads no version, so none it moved to
// before a rollback is handed out.
func TestAWorkerReadsNoVersionInTheTransactionThatMovedIt(t *testing.T) {
	f := newDecisionFixture(t)
	env, _, rev := f.newDeployed(t, "dec-version-leak", "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	ctx := context.Background()
	st := f.status(t, env, "uid-1", f.version(t, env), rev, true)
	for what, call := range map[string]func(pgx.Tx) error{
		"a status": func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `SELECT delivery_report_status($1, $2, $3, 'uid-1', $4, $5, $5, $5, true, $6, $7, 1, '[]')`,
				env.CellID, env.UID, st.Version, env.PlacementEpoch, rev, st.SnapshotDigest, s)
			return err
		},
		"a request": func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `SELECT delivery_request_certification($1, 30)`, env.UID)
			return err
		},
	} {
		for _, read := range []string{
			`SELECT status_version FROM delivery_cell_states WHERE environment_uid = $1`,
			`SELECT status_version FROM delivery_certification_requests WHERE environment_uid = $1`,
		} {
			tx, _ := f.beginWorker(t)
			if err := call(tx); err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, doutTenant); err != nil {
				t.Fatal(err)
			}
			var v int64
			err := tx.QueryRow(ctx, read, env.UID).Scan(&v)
			_ = tx.Rollback(ctx)
			if !isDeliverySQLState(err, "42501") {
				t.Fatalf("%s, then %q in its transaction: %d, %v; want permission denied", what, read, v, err)
			}
		}
		tx, _ := f.beginWorker(t)
		if err := call(tx); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		_, err := tx.Exec(ctx, `SELECT delivery_status_versions($1, ARRAY[$2::uuid])`, env.CellID, env.UID)
		_ = tx.Rollback(ctx)
		if !isDeliverySQLState(err, workerRefusal) {
			t.Fatalf("%s, then the versions in its transaction: %v, want %s", what, err, workerRefusal)
		}
	}
}

// 000107 and its rollback take the delivery tables all at once and never wait while they
// hold part of them: a report that holds the cell states and then reads the environments
// goes on while the migration waits, instead of closing a cycle with it. The up migration
// runs over the schema it already made, so past its locks it stops at its first column.
func TestTheDecisionMigrationWaitsHoldingNothing(t *testing.T) {
	for _, step := range []struct {
		file string
		want string
	}{
		{"000107_delivery_decision.up.sql", "42701"},
		{"000107_delivery_decision.down.sql", ""},
	} {
		t.Run(step.file, func(t *testing.T) {
			f := newDecisionFixture(t)
			ctx := context.Background()
			report, err := f.owner(t).Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = report.Rollback(ctx) }()
			if _, err := report.Exec(ctx, `LOCK TABLE delivery_cell_states IN ROW EXCLUSIVE MODE`); err != nil {
				t.Fatal(err)
			}
			migration, err := f.owner(t).Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = migration.Rollback(ctx) }()
			var pid int32
			if err := migration.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := migration.Exec(ctx, migrationStatements(t, step.file))
				done <- err
			}()
			// The migration is waiting: asleep between two tries, or, holding part of the
			// tables, on the lock the report holds.
			waitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			for {
				var waiting bool
				if err := f.owner(t).QueryRow(waitCtx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
					WHERE pid = $1 AND (wait_event = 'PgSleep' OR wait_event_type = 'Lock'))`, pid).Scan(&waiting); err != nil {
					t.Fatalf("the migration's wait: %v", err)
				}
				if waiting {
					break
				}
			}
			if _, err := report.Exec(ctx, `SELECT count(*) FROM delivery_environments`); err != nil {
				t.Fatalf("the report reads the environments while %s waits: %v", step.file, err)
			}
			if err := report.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			err = <-done
			if step.want == "" && err != nil || step.want != "" && !isDeliverySQLState(err, step.want) {
				t.Fatalf("%s after the report: %v, want %q", step.file, err, step.want)
			}
		})
	}
}

// A status holds at most 64 components and a revision certifies only when one status
// reports all of them: a revision of 65 is refused when it begins, one of 64 begins.
func TestARevisionHoldsAtMostTheComponentsOneStatusReports(t *testing.T) {
	f := newDecisionFixture(t)
	env := f.environment(t, doutTenant, "dec-component-bound", "cell-0")
	names := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("app-%02d", i)
		}
		return out
	}
	in := operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "bound")
	in.Snapshot = snapshotOf("bound", names(65)...)
	if _, err := f.tryBegin(t, in); !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
		t.Fatalf("begin a revision of 65 components: %v, want ErrDeliveryInvalidRequest", err)
	}
	in.Snapshot = snapshotOf("bound", names(64)...)
	f.beginOp(t, in)
}

// A status of a new session is taken whatever report number an ended session reached: a
// report of the new session overtakes nothing of the ended one.
func TestAStatusOfANewSessionIsTakenWhateverTheEndedSessionReached(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dec-new-session-seq", "web")
	ended, current := uuid.NewString(), uuid.NewString()
	for seq := int64(1); seq <= 3; seq++ {
		f.observe(t, "cell-0", ended, seq)
	}
	f.statusIn(t, env, "uid-1", ended, 3, false, component(env, rev, "web", "Stalled"))
	f.observe(t, "cell-0", current, 1)
	r := f.request(t, env)
	if !f.statusIn(t, env, "uid-1", current, 1, true, component(env, rev, "web", "Ready")) {
		t.Fatal("the new session's first status was not taken")
	}
	f.wantDecision(t, env, r, ports.DeliveryDecisionActivated)
	f.ended(t, env, op, "succeeded", 1)
}

// waitBehind waits until the one backend that runs call waits on a lock that the backend
// blocker holds, and returns its pid.
func (f decisionFixture) waitBehind(t *testing.T, call string, blocker int32) int32 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for {
		var pids []int32
		if err := f.admin.QueryRow(ctx, `SELECT COALESCE(array_agg(pid), '{}') FROM pg_stat_activity
			WHERE pid <> pg_backend_pid() AND strpos(query, $1) > 0 AND state = 'active'
			  AND $2::int = ANY (pg_blocking_pids(pid))`, call, blocker).Scan(&pids); err != nil {
			t.Fatalf("the wait of %s behind %d: %v", call, blocker, err)
		}
		switch len(pids) {
		case 0:
		case 1:
			return pids[0]
		default:
			t.Fatalf("%d backends run %s behind %d, want one", len(pids), call, blocker)
		}
	}
}

// A status the cell overtook stays overtaken when the status that overtook it came back
// unchanged in a report the session had already passed: the Ready of report 2 does not
// replace the same negative content of report 3, delivered after report 4 opened.
func TestAStatusOvertakenByAnUnchangedOneReplacesNothing(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dec-overtaken-unchanged", "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	r := f.request(t, env)
	negative := []ports.DeliveryComponent{component(env, rev, "web", "Stalled")}
	f.statusIn(t, env, "uid-1", s, 1, false, negative...)
	f.observe(t, "cell-0", s, 2)
	late := f.status(t, env, "uid-1", f.version(t, env), rev, true)
	late.SessionID, late.ReportSeq, late.Components = s, 2, []ports.DeliveryComponent{component(env, rev, "web", "Ready")}
	f.observe(t, "cell-0", s, 3)
	again := f.status(t, env, "uid-1", f.version(t, env), rev, false)
	again.SessionID, again.ReportSeq, again.Components = s, 3, negative
	f.observe(t, "cell-0", s, 4)
	if changed, err := f.agent.ReportStatus(context.Background(), again); err != nil || changed {
		t.Fatalf("the same negative status of report 3 after report 4 opened: %v, %v; want unchanged", changed, err)
	}
	if _, err := f.agent.ReportStatus(context.Background(), late); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("the overtaken status of report 2: %v, want ErrDeliveryStatusStale", err)
	}
	if got := f.cellState(t, env); got.Status == nil || got.Status.Ready {
		t.Fatalf("the held status after the overtaken one = %+v, want the negative one", got.Status)
	}
	f.wantDecision(t, env, r, ports.DeliveryDecisionNegative)
	f.ended(t, env, op, "in_flight", 0)
}

// 000107 refuses only what it could never decide: a revision written before it, of more
// than 64 components or not JSON, is kept, and the bound holds for every later one; an
// operation in flight of such a revision stops the migration until it ends.
func TestTheDecisionMigrationKeepsTheRevisionsWrittenBeforeIt(t *testing.T) {
	f := newDecisionFixture(t)
	ctx := context.Background()
	inFlight := f.environment(t, doutTenant, "dec-migrate-in-flight", "cell-0")
	ended := f.environment(t, doutTenant, "dec-migrate-ended", "cell-0")
	names := make([]string, 65)
	for i := range names {
		names[i] = fmt.Sprintf("app-%02d", i)
	}
	for _, c := range []struct {
		name     string
		inFlight bool
		want     string
	}{
		{"kept", false, ""},
		{"in flight", true, "23514"},
	} {
		t.Run(c.name, func(t *testing.T) {
			tx, err := f.admin.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, migrationStatements(t, "000107_delivery_decision.down.sql")); err != nil {
				t.Fatalf("roll back 000107: %v", err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO delivery_revisions (environment_uid, revision, tenant_id,
				placement_epoch, cell_id, operation_id, operation_kind, request_digest, snapshot, snapshot_digest)
				VALUES ($1, 1, $2, 1, 'cell-0', gen_random_uuid(), 'deploy', $3, $4, $5),
				       ($1, 2, $2, 1, 'cell-0', gen_random_uuid(), 'deploy', $3, $6, $7)`,
				ended.UID, doutTenant, store.SnapshotDigest([]byte("r")), []byte("snapshot:opaque"),
				store.SnapshotDigest([]byte("snapshot:opaque")), snapshotOf("wide", names...),
				store.SnapshotDigest(snapshotOf("wide", names...))); err != nil {
				t.Fatalf("revisions before 000107: %v", err)
			}
			if c.inFlight {
				if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, doutTenant); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Exec(ctx, `SELECT * FROM delivery_begin_operation($1, $2, gen_random_uuid(), 'deploy', $3, $4, 'rel-1', NULL, '')`,
					doutTenant, inFlight.UID, store.SnapshotDigest([]byte("q")), []byte("snapshot:opaque")); err != nil {
					t.Fatalf("an operation in flight before 000107: %v", err)
				}
			}
			_, err = tx.Exec(ctx, migrationStatements(t, "000107_delivery_decision.up.sql"))
			if c.want != "" {
				if !isDeliverySQLState(err, c.want) {
					t.Fatalf("000107 over an operation in flight of an opaque snapshot: %v, want %s", err, c.want)
				}
				return
			}
			if err != nil {
				t.Fatalf("000107 over revisions written before it: %v", err)
			}
			_, err = tx.Exec(ctx, `INSERT INTO delivery_revisions (environment_uid, revision, tenant_id,
				placement_epoch, cell_id, operation_id, operation_kind, request_digest, snapshot, snapshot_digest)
				VALUES ($1, 3, $2, 1, 'cell-0', gen_random_uuid(), 'deploy', $3, $4, $5)`,
				ended.UID, doutTenant, store.SnapshotDigest([]byte("r")), snapshotOf("wide", names...),
				store.SnapshotDigest(snapshotOf("wide", names...)))
			if !isDeliverySQLState(err, "23514") {
				t.Fatalf("a revision of 65 components after 000107: %v, want 23514", err)
			}
		})
	}
}

// 000107 moves every status version by one: a status the cell read at a version a rolled
// back transaction showed before the migration is stale after it.
func TestTheDecisionMigrationMovesEveryStatusVersion(t *testing.T) {
	f := newDecisionFixture(t)
	env, _, _ := f.newDeployed(t, "dec-migrate-version", "web")
	ctx := context.Background()
	tx, err := f.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	version := func() int64 {
		t.Helper()
		var v int64
		if err := tx.QueryRow(ctx, `SELECT status_version FROM delivery_cell_states WHERE environment_uid = $1`, env.UID).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if _, err := tx.Exec(ctx, migrationStatements(t, "000107_delivery_decision.down.sql")); err != nil {
		t.Fatalf("roll back 000107: %v", err)
	}
	before := version()
	if _, err := tx.Exec(ctx, migrationStatements(t, "000107_delivery_decision.up.sql")); err != nil {
		t.Fatalf("000107: %v", err)
	}
	if got := version(); got != before+1 {
		t.Fatalf("status version after 000107 = %d, want %d", got, before+1)
	}
}
