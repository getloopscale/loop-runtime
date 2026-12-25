// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deliverydecision"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The worker that ends a delivery operation by its decision (formal/delivery/
// ActivationDecision.tla: the activator's Request and Activate, with AskAgain). Each pass
// asks for a certification of every environment with an operation in flight and decides on
// it. Only the success path is the worker's for now: an operation the cell never certifies
// stays in flight, with no terminal. Every call runs under READ COMMITTED and is repeated
// whole only on a serialization failure, a deadlock, or the check that a pending operation
// waits behind the one in flight (#1615); any other error is the pass's error for that
// environment, at once.

func decisionWorker(f decisionFixture) *deliverydecision.Worker {
	return &deliverydecision.Worker{Store: f.activator, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

// resultOf is what a pass did with env.
func resultOf(results []deliverydecision.Result, env ports.DeliveryEnvironment) (deliverydecision.Result, bool) {
	for _, r := range results {
		if r.EnvironmentUID == env.UID {
			return r, true
		}
	}
	return deliverydecision.Result{}, false
}

// passOn runs one pass of w and returns what it did with env.
func passOn(t *testing.T, ctx context.Context, w *deliverydecision.Worker, env ports.DeliveryEnvironment) deliverydecision.Result {
	t.Helper()
	results, err := w.Pass(ctx)
	if err != nil {
		t.Fatalf("pass: %v", err)
	}
	r, ok := resultOf(results, env)
	if !ok {
		t.Fatalf("the pass did not take environment %s", env.UID)
	}
	return r
}

// wantPass runs one pass and wants env decided as want, with no error.
func wantPass(t *testing.T, w *deliverydecision.Worker, env ports.DeliveryEnvironment, want ports.DeliveryDecisionOutcome) deliverydecision.Result {
	t.Helper()
	r := passOn(t, context.Background(), w, env)
	if r.Err != nil || r.Decision.Outcome != want {
		t.Fatalf("pass on %s = %+v, want %s and no error", env.UID, r, want)
	}
	return r
}

// succeededOnce wants the operation ended as succeeded, the ACTIVE pointer on rev, and
// exactly one terminal event, deploy.succeeded.
func (f decisionFixture) succeededOnce(t *testing.T, env ports.DeliveryEnvironment, op string, rev int64) {
	t.Helper()
	f.ended(t, env, op, "succeeded", 1)
	if got := f.events(t, env, op); got[0].Type != "deploy.succeeded" {
		t.Fatalf("terminal event = %s, want deploy.succeeded", got[0].Type)
	}
	if got := f.activeRevision(t, env); got == nil || *got != rev {
		t.Fatalf("active revision = %v, want %d", got, rev)
	}
}

func (f decisionFixture) requests(t *testing.T, env ports.DeliveryEnvironment) (issued, closed int) {
	t.Helper()
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*), count(closed_at) FROM delivery_certification_requests
		WHERE environment_uid = $1`, env.UID).Scan(&issued, &closed); err != nil {
		t.Fatal(err)
	}
	return issued, closed
}

// A pass asks for the certification; the cell's next status, read after the request,
// certifies the revision, and the next pass activates it: the operation ends with its one
// deploy.succeeded.
func TestTheDecisionWorkerActivatesACertifiedRevision(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, op, rev := f.newDeployed(t, "dw-certified", "web", "worker")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	// The first pass issues the request; no status read after it exists yet.
	wantPass(t, w, env, ports.DeliveryDecisionNotReady)
	f.ended(t, env, op, "in_flight", 0)
	f.ready(t, env, rev, s, 1, "web", "worker")
	r := wantPass(t, w, env, ports.DeliveryDecisionActivated)
	if r.Decision.OperationID != op || r.Decision.Revision != rev {
		t.Fatalf("decision = %+v, want operation %s revision %d", r.Decision, op, rev)
	}
	f.succeededOnce(t, env, op, rev)
	if issued, closed := f.requests(t, env); issued != 1 || closed != 1 {
		t.Fatalf("requests issued %d, closed %d; want the one request, closed by the activation", issued, closed)
	}
	// The operation ended: the next pass does not take the environment again.
	results, err := w.Pass(context.Background())
	if err != nil {
		t.Fatalf("pass: %v", err)
	}
	if r, ok := resultOf(results, env); ok {
		t.Fatalf("a pass after the activation took %s again: %+v", env.UID, r)
	}
	f.ended(t, env, op, "succeeded", 1)
}

// ActivationDecision -without-validity and AskAgain: a request past its 30 seconds activates
// nothing, even with a status Ready read after it. The pass asks again, and only a status
// read after the new request certifies.
func TestTheDecisionWorkerActivatesNothingOnAnExpiredCertification(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, op, rev := f.newDeployed(t, "dw-expired", "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	wantPass(t, w, env, ports.DeliveryDecisionNotReady)
	f.ready(t, env, rev, s, 1, "web")
	f.age(t, env, ports.DefaultCertificationValidity+time.Second)
	wantPass(t, w, env, ports.DeliveryDecisionNotReady)
	f.ended(t, env, op, "in_flight", 0)
	if got := f.activeRevision(t, env); got != nil {
		t.Fatalf("active revision after an expired certification = %d, want none", *got)
	}
	if issued, closed := f.requests(t, env); issued != 2 || closed != 0 {
		t.Fatalf("requests issued %d, closed %d; want a second request and none closed", issued, closed)
	}
	f.observe(t, "cell-0", s, 2)
	f.ready(t, env, rev, s, 2, "web")
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	f.succeededOnce(t, env, op, rev)
}

// The worker has the success path only: a component not Ready, or a cell that stopped
// reporting, leaves the operation in flight, with no terminal and no deploy.failed.
func TestTheDecisionWorkerLeavesAnUncertifiedOperationInFlight(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, op, rev := f.newDeployed(t, "dw-negative", "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	wantPass(t, w, env, ports.DeliveryDecisionNotReady)
	f.statusIn(t, env, "uid-1", s, 1, true, component(env, rev, "web", "Stalled"))
	for i := 0; i < 3; i++ {
		wantPass(t, w, env, ports.DeliveryDecisionNegative)
	}
	f.elapse(t, "cell-0", observationTimeout+time.Second)
	if r := passOn(t, context.Background(), w, env); r.Err != nil || r.Decision.Outcome != "" ||
		!errors.Is(r.Wait, ports.ErrDeliveryObservationUnavailable) {
		t.Fatalf("pass on an unobserved cell = %+v, want a wait for the observation and no error", r)
	}
	f.ended(t, env, op, "in_flight", 0)
	if got := f.activeRevision(t, env); got != nil {
		t.Fatalf("active revision = %d, want none", *got)
	}
}

// Two workers at once, as two processes that both hold the lease for a moment (a fenced
// leader still running its pass): both wait on the environment, both decide on the same
// request, and the operation ends once, with one deploy.succeeded.
func TestTwoDecisionWorkersEndTheOperationOnce(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dw-two", "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	wantPass(t, decisionWorker(f), env, ports.DeliveryDecisionNotReady)
	f.ready(t, env, rev, s, 1, "web")

	ctx := context.Background()
	hold, err := f.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(ctx) }()
	if _, err := hold.Exec(ctx, `SELECT 1 FROM delivery_environments WHERE environment_uid = $1 FOR NO KEY UPDATE`, env.UID); err != nil {
		t.Fatal(err)
	}
	passes := make([][]deliverydecision.Result, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range passes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			passes[i], errs[i] = decisionWorker(f).Pass(ctx)
		}()
	}
	f.waitLocked(t, "delivery_request_certification", 2)
	if err := hold.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatalf("passes: %v", err)
	}
	results := make([]deliverydecision.Result, 0, len(passes))
	for _, p := range passes {
		r, ok := resultOf(p, env)
		if !ok {
			t.Fatalf("a pass did not take environment %s: %+v", env.UID, p)
		}
		results = append(results, r)
	}
	activated := 0
	for _, r := range results {
		if r.Err != nil {
			t.Fatalf("pass = %+v, want no error", r)
		}
		switch r.Decision.Outcome {
		case ports.DeliveryDecisionActivated:
			activated++
		case ports.DeliveryDecisionStale:
		default:
			t.Fatalf("pass = %+v, want activated or stale", r)
		}
	}
	if activated != 1 {
		t.Fatalf("passes %+v activated %d times, want once", results, activated)
	}
	f.succeededOnce(t, env, op, rev)
}

// waitLocked waits until n backends that run call wait on a lock.
func (f decisionFixture) waitLocked(t *testing.T, call string, n int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for {
		var got int
		if err := f.admin.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE pid <> pg_backend_pid() AND strpos(query, $1) > 0 AND state = 'active' AND wait_event_type = 'Lock'`,
			call).Scan(&got); err != nil {
			t.Fatalf("the wait of %d backends running %s: %v", n, call, err)
		}
		if got == n {
			return
		}
		if got > n {
			t.Fatalf("%d backends wait running %s, want %d", got, call, n)
		}
	}
}

// waitGone waits until the backend pid has ended.
func (f decisionFixture) waitGone(t *testing.T, pid int32) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for {
		var alive bool
		if err := f.admin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid = $1)`, pid).Scan(&alive); err != nil {
			t.Fatalf("the end of backend %d: %v", pid, err)
		}
		if !alive {
			return
		}
	}
}

// The lease lost in the middle of a pass: the loops' context is cancelled while the
// decision waits on the environment. The decision does not commit, nothing is repeated
// after the cancellation, and the next leader's pass ends the operation once.
func TestADecisionWorkerThatLosesItsLeaseMidPassEndsNothing(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dw-lease", "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	wantPass(t, decisionWorker(f), env, ports.DeliveryDecisionNotReady)
	f.ready(t, env, rev, s, 1, "web")

	bg := context.Background()
	hold, err := f.admin.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(bg) }()
	var holder int32
	if err := hold.QueryRow(bg, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	// The request is current, so the pass gets to the decision; the lock on the request
	// holds the decision there.
	if _, err := hold.Exec(bg, `SELECT 1 FROM delivery_certification_requests WHERE environment_uid = $1 FOR UPDATE`, env.UID); err != nil {
		t.Fatal(err)
	}
	lease, lose := context.WithCancel(bg)
	type pass struct {
		results []deliverydecision.Result
		err     error
	}
	done := make(chan pass, 1)
	go func() {
		results, err := decisionWorker(f).Pass(lease)
		done <- pass{results, err}
	}()
	decider := f.waitBehind(t, "delivery_decide", holder)
	lose()
	p := <-done
	r, ok := resultOf(p.results, env)
	if !ok || !errors.Is(r.Err, context.Canceled) || r.Decision.Outcome != "" || !errors.Is(p.err, context.Canceled) {
		t.Fatalf("pass after the lease was lost = %+v, %v (taken %v), want the context's cancellation", r, p.err, ok)
	}
	// The decision's backend still waits on the request: let it go, and wait until it is
	// gone, so whatever it would commit is committed before the check.
	if err := hold.Rollback(bg); err != nil {
		t.Fatal(err)
	}
	f.waitGone(t, decider)
	f.ended(t, env, op, "in_flight", 0)
	if issued, closed := f.requests(t, env); issued != 1 || closed != 0 {
		t.Fatalf("requests issued %d, closed %d after the lost lease; want the one request, open", issued, closed)
	}
	wantPass(t, decisionWorker(f), env, ports.DeliveryDecisionActivated)
	f.succeededOnce(t, env, op, rev)
}

// failTerminals makes the insert of the environment's terminal event raise code (with
// constraint, when not empty) on its first times inserts, and counts the inserts tried.
// It returns the count's reader.
func (f decisionFixture) failTerminals(t *testing.T, env ports.DeliveryEnvironment, code, constraint string, times int) func() int64 {
	t.Helper()
	ctx := context.Background()
	name := "dw_fail_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	raise := fmt.Sprintf(`RAISE EXCEPTION 'terminal refused by the test' USING ERRCODE = '%s'`, code)
	if constraint != "" {
		raise += fmt.Sprintf(`, CONSTRAINT = '%s'`, constraint)
	}
	// SECURITY DEFINER: the decision runs as the functions' owner, which has no right on
	// the test's sequence.
	for _, q := range []string{
		`CREATE SEQUENCE ` + name,
		fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
			SET search_path = pg_catalog, public AS $$
			BEGIN IF nextval('%s') <= %d THEN %s; END IF; RETURN NEW; END $$`, name, name, times, raise),
		fmt.Sprintf(`CREATE TRIGGER %s BEFORE INSERT ON platform_events FOR EACH ROW
			WHEN (NEW.idempotency_key LIKE 'delivery/' || '%s' || '/%%') EXECUTE FUNCTION %s()`, name, env.UID, name),
	} {
		if _, err := f.admin.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	t.Cleanup(func() {
		for _, q := range []string{`DROP TRIGGER IF EXISTS ` + name + ` ON platform_events`,
			`DROP FUNCTION IF EXISTS ` + name + `()`, `DROP SEQUENCE IF EXISTS ` + name} {
			if _, err := f.admin.Exec(context.Background(), q); err != nil {
				t.Errorf("%s: %v", q, err)
			}
		}
	})
	return func() int64 {
		var tried int64
		var called bool
		if err := f.admin.QueryRow(ctx, `SELECT last_value, is_called FROM `+name).Scan(&tried, &called); err != nil {
			t.Fatal(err)
		}
		if !called {
			return 0
		}
		return tried
	}
}

// certified brings an environment to a decision that activates: a request, and a status
// Ready read after it.
func (f decisionFixture) certified(t *testing.T, w *deliverydecision.Worker, name string) (ports.DeliveryEnvironment, string, int64) {
	t.Helper()
	env, op, rev := f.newDeployed(t, name, "web")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	wantPass(t, w, env, ports.DeliveryDecisionNotReady)
	f.ready(t, env, rev, s, 1, "web")
	return env, op, rev
}

// #1615: the decision's transaction is repeated whole on 40001, 40P01 and the 23514 of
// delivery_environments_pending_behind_inflight, a bounded number of times; the repetition
// activates once. Any other error, another 23514 included, fails the pass for the
// environment at once, after one attempt.
func TestTheDecisionWorkerRepeatsOnlyTheTransientRefusals(t *testing.T) {
	for _, c := range []struct{ name, code, constraint string }{
		{"serialization failure", "40001", ""},
		{"deadlock", "40P01", ""},
		{"a pending operation behind the one in flight", "23514", "delivery_environments_pending_behind_inflight"},
	} {
		t.Run(c.name+" once", func(t *testing.T) {
			f := newDecisionFixture(t)
			w := decisionWorker(f)
			env, op, rev := f.certified(t, w, "dw-again-"+strings.ToLower(c.code))
			tried := f.failTerminals(t, env, c.code, c.constraint, 1)
			wantPass(t, w, env, ports.DeliveryDecisionActivated)
			if got := tried(); got != 2 {
				t.Fatalf("terminal inserts tried = %d, want the refused one and its repetition", got)
			}
			f.succeededOnce(t, env, op, rev)
		})
	}
	t.Run("serialization failure every time", func(t *testing.T) {
		f := newDecisionFixture(t)
		w := decisionWorker(f)
		env, op, _ := f.certified(t, w, "dw-again-always")
		tried := f.failTerminals(t, env, "40001", "", 1000)
		r := passOn(t, context.Background(), w, env)
		if pgCode(r.Err) != "40001" || r.Decision.Outcome != "" {
			t.Fatalf("pass = %+v, want the serialization failure after the last attempt", r)
		}
		if got := tried(); got != store.DeliveryWorkerAttempts {
			t.Fatalf("terminal inserts tried = %d, want %d", got, store.DeliveryWorkerAttempts)
		}
		f.ended(t, env, op, "in_flight", 0)
	})
	for _, c := range []struct{ name, code, constraint string }{
		{"another check", "23514", "delivery_environments_other_check"},
		{"a check without a constraint", "23514", ""},
		{"a unique violation", "23505", ""},
		{"a raised error", "P0001", ""},
	} {
		t.Run(c.name+" is not repeated", func(t *testing.T) {
			f := newDecisionFixture(t)
			w := decisionWorker(f)
			env, op, _ := f.certified(t, w, "dw-once-"+strings.ToLower(c.code))
			tried := f.failTerminals(t, env, c.code, c.constraint, 1)
			r := passOn(t, context.Background(), w, env)
			if pgCode(r.Err) != c.code || r.Decision.Outcome != "" {
				t.Fatalf("pass = %+v, want the %s at once", r, c.code)
			}
			if got := tried(); got != 1 {
				t.Fatalf("terminal inserts tried = %d, want 1", got)
			}
			f.ended(t, env, op, "in_flight", 0)
		})
	}
}

// The decision runs under READ COMMITTED whatever the session's default.
func TestTheDecisionWorkerDecidesUnderReadCommitted(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, op, rev := f.certified(t, w, "dw-isolation")
	ctx := context.Background()
	name := "dw_iso_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	for _, q := range []string{
		`CREATE TABLE ` + name + ` (isolation TEXT)`,
		fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
			SET search_path = pg_catalog, public AS $$
			BEGIN INSERT INTO %s VALUES (current_setting('transaction_isolation')); RETURN NEW; END $$`, name, name),
		fmt.Sprintf(`CREATE TRIGGER %s BEFORE INSERT ON platform_events FOR EACH ROW
			WHEN (NEW.idempotency_key LIKE 'delivery/' || '%s' || '/%%') EXECUTE FUNCTION %s()`, name, env.UID, name),
		`ALTER ROLE loop_runtime_worker SET default_transaction_isolation = 'repeatable read'`,
	} {
		if _, err := f.admin.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	t.Cleanup(func() {
		for _, q := range []string{`ALTER ROLE loop_runtime_worker RESET default_transaction_isolation`,
			`DROP TRIGGER IF EXISTS ` + name + ` ON platform_events`, `DROP FUNCTION IF EXISTS ` + name + `()`,
			`DROP TABLE IF EXISTS ` + name} {
			if _, err := f.admin.Exec(context.Background(), q); err != nil {
				t.Errorf("%s: %v", q, err)
			}
		}
	})
	// The worker pool's connections opened before the role changed keep the old default:
	// close them, so the next ones start under REPEATABLE READ.
	f.worker.Reset()
	var def string
	if err := f.worker.QueryRow(ctx, `SHOW default_transaction_isolation`).Scan(&def); err != nil || def != "repeatable read" {
		t.Fatalf("the worker's default isolation = %q, %v; want repeatable read", def, err)
	}
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	var got string
	if err := f.admin.QueryRow(ctx, `SELECT isolation FROM `+name).Scan(&got); err != nil || got != "read committed" {
		t.Fatalf("the terminal was written under %q, %v; want read committed", got, err)
	}
	f.succeededOnce(t, env, op, rev)
}
