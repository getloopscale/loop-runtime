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
	"github.com/jackc/pgx/v5"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deliverydecision"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The worker that ends a delivery operation by its decision (formal/delivery/
// ActivationDecision.tla: the activator's Request and Activate, with AskAgain). Each pass
// asks for a certification of every environment with an operation in flight and decides on
// it. An operation the cell does not certify stays in flight while its progress deadline
// lasts; its failure is in delivery_decision_worker_failure_test.go. Every call runs under READ COMMITTED and is repeated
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

// Inside the progress budget, a component not Ready, or a cell that stopped reporting,
// leaves the operation in flight, with no terminal and no deploy.failed.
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
	return f.failInserts(t, "platform_events", "NEW.idempotency_key LIKE 'delivery/' || '"+env.UID+"' || '/%'", code, constraint, times)
}

// failRequests does as failTerminals with the inserts of the environment's certification
// requests.
func (f decisionFixture) failRequests(t *testing.T, env ports.DeliveryEnvironment, code, constraint string, times int) func() int64 {
	t.Helper()
	return f.failInserts(t, "delivery_certification_requests", "NEW.environment_uid = '"+env.UID+"'::uuid", code, constraint, times)
}

func (f decisionFixture) failInserts(t *testing.T, table, when, code, constraint string, times int) func() int64 {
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
		fmt.Sprintf(`CREATE TRIGGER %s BEFORE INSERT ON %s FOR EACH ROW WHEN (%s) EXECUTE FUNCTION %s()`, name, table, when, name),
	} {
		if _, err := f.admin.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	t.Cleanup(func() {
		for _, q := range []string{`DROP TRIGGER IF EXISTS ` + name + ` ON ` + table,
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
	written := f.recordIsolation(t, "platform_events", "NEW.idempotency_key LIKE 'delivery/' || '"+env.UID+"' || '/%'")
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	if got := written(); got != "read committed" {
		t.Fatalf("the terminal was written under %q; want read committed", got)
	}
	f.succeededOnce(t, env, op, rev)
}

// The request runs in a transaction of its own under READ COMMITTED too.
func TestTheDecisionWorkerRequestsUnderReadCommitted(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, _, _ := f.newDeployed(t, "dw-request-isolation", "web")
	f.observe(t, "cell-0", uuid.NewString(), 1)
	written := f.recordIsolation(t, "delivery_certification_requests", "NEW.environment_uid = '"+env.UID+"'::uuid")
	wantPass(t, w, env, ports.DeliveryDecisionNotReady)
	if got := written(); got != "read committed" {
		t.Fatalf("the request was written under %q; want read committed", got)
	}
}

// recordIsolation makes the worker role's sessions default to REPEATABLE READ and records
// the isolation of each insert into table that matches when; the returned function reads
// the one recorded.
func (f decisionFixture) recordIsolation(t *testing.T, table, when string) func() string {
	t.Helper()
	ctx := context.Background()
	name := "dw_iso_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	for _, q := range []string{
		`CREATE TABLE ` + name + ` (isolation TEXT)`,
		fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
			SET search_path = pg_catalog, public AS $$
			BEGIN INSERT INTO %s VALUES (current_setting('transaction_isolation')); RETURN NEW; END $$`, name, name),
		fmt.Sprintf(`CREATE TRIGGER %s BEFORE INSERT ON %s FOR EACH ROW WHEN (%s) EXECUTE FUNCTION %s()`, name, table, when, name),
		`ALTER ROLE loop_runtime_worker SET default_transaction_isolation = 'repeatable read'`,
	} {
		if _, err := f.admin.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	t.Cleanup(func() {
		for _, q := range []string{`ALTER ROLE loop_runtime_worker RESET default_transaction_isolation`,
			`DROP TRIGGER IF EXISTS ` + name + ` ON ` + table, `DROP FUNCTION IF EXISTS ` + name + `()`,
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
	return func() string {
		t.Helper()
		var got string
		if err := f.admin.QueryRow(context.Background(), `SELECT isolation FROM `+name).Scan(&got); err != nil {
			t.Fatalf("read the recorded isolation: %v", err)
		}
		return got
	}
}

// The request is the same kind of transaction as the decision: repeated on a transient
// refusal, and any other error is the pass's error for the environment, not a wait.
func TestTheDecisionWorkerRequestsUnderTheSameRule(t *testing.T) {
	t.Run("a serialization failure is repeated", func(t *testing.T) {
		f := newDecisionFixture(t)
		w := decisionWorker(f)
		env, _, _ := f.newDeployed(t, "dw-request-again", "web")
		f.observe(t, "cell-0", uuid.NewString(), 1)
		tried := f.failRequests(t, env, "40001", "", 1)
		wantPass(t, w, env, ports.DeliveryDecisionNotReady)
		if got := tried(); got != 2 {
			t.Fatalf("request inserts tried = %d, want the refused one and its repetition", got)
		}
	})
	t.Run("a raised error fails the environment at once", func(t *testing.T) {
		f := newDecisionFixture(t)
		w := decisionWorker(f)
		env, op, _ := f.newDeployed(t, "dw-request-once", "web")
		f.observe(t, "cell-0", uuid.NewString(), 1)
		tried := f.failRequests(t, env, "P0001", "", 1)
		r := passOn(t, context.Background(), w, env)
		if pgCode(r.Err) != "P0001" || r.Wait != nil || r.Decision.Outcome != "" {
			t.Fatalf("pass = %+v, want the raised error, not a wait", r)
		}
		if got := tried(); got != 1 {
			t.Fatalf("request inserts tried = %d, want 1", got)
		}
		f.ended(t, env, op, "in_flight", 0)
	})
}

// certifiedAll brings environments to a decision that activates, with one pass for all:
// a pass decides every environment in flight, so each must be deployed before it.
func (f decisionFixture) certifiedAll(t *testing.T, w *deliverydecision.Worker, names ...string) []certifiedEnv {
	t.Helper()
	var out []certifiedEnv
	for _, name := range names {
		var c certifiedEnv
		c.env, c.op, c.rev = f.newDeployed(t, name, "web")
		out = append(out, c)
	}
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	results, err := w.Pass(context.Background())
	if err != nil {
		t.Fatalf("pass: %v", err)
	}
	for _, c := range out {
		if r, ok := resultOf(results, c.env); !ok || r.Decision.Outcome != ports.DeliveryDecisionNotReady {
			t.Fatalf("first pass on %s = %+v (taken %v), want not_ready", c.env.UID, r, ok)
		}
		f.ready(t, c.env, c.rev, s, 1, "web")
	}
	return out
}

type certifiedEnv struct {
	env ports.DeliveryEnvironment
	op  string
	rev int64
}

// holdEnvironment holds the environment's row, as a decision in flight does, until the
// returned transaction ends; it returns the holder's pid too.
func (f decisionFixture) holdEnvironment(t *testing.T, env ports.DeliveryEnvironment) (pgx.Tx, int32) {
	t.Helper()
	bg := context.Background()
	hold, err := f.admin.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hold.Rollback(bg) })
	var holder int32
	if err := hold.QueryRow(bg, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	if _, err := hold.Exec(bg, `SELECT 1 FROM delivery_environments WHERE environment_uid = $1 FOR NO KEY UPDATE`, env.UID); err != nil {
		t.Fatal(err)
	}
	return hold, holder
}

type passOutcome struct {
	results []deliverydecision.Result
	err     error
}

func startPass(w *deliverydecision.Worker) <-chan passOutcome {
	done := make(chan passOutcome, 1)
	go func() {
		results, err := w.Pass(context.Background())
		done <- passOutcome{results, err}
	}()
	return done
}

// failAfter bounds a wait the test expects to end: it fails the test instead of hanging it.
const failAfter = 30 * time.Second

// One environment whose row is held does not hold up the others: they are decided while
// it waits.
func TestADecisionWorkerPassIsNotHeldUpByOneEnvironment(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	w.CallTimeout = time.Hour
	envs := f.certifiedAll(t, w, "dw-held-a", "dw-held-b")
	// The pass takes environments in UUID order: hold the first, so a pass one at a time
	// would never reach the second while the first waits.
	held, free := envs[0], envs[1]
	if free.env.UID < held.env.UID {
		held, free = free, held
	}
	hold, holder := f.holdEnvironment(t, held.env)
	done := startPass(w)
	waiter := f.waitBehind(t, "delivery_request_certification", holder)
	bound := time.Now().Add(failAfter)
	for {
		if state, _ := f.operationState(t, free.env, free.op); state == "succeeded" {
			break
		}
		if time.Now().After(bound) {
			t.Fatalf("%s was not decided in %s while %s waited", free.env.UID, failAfter, held.env.UID)
		}
	}
	var stillWaiting bool
	if err := f.admin.QueryRow(context.Background(), `SELECT $1::int = ANY (pg_blocking_pids($2))`, holder, waiter).Scan(&stillWaiting); err != nil {
		t.Fatal(err)
	}
	if !stillWaiting {
		t.Fatalf("backend %d no longer waits on the held environment: the free one was not decided alongside it", waiter)
	}
	f.succeededOnce(t, free.env, free.op, free.rev)
	if err := hold.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	p := <-done
	if p.err != nil {
		t.Fatalf("pass: %v", p.err)
	}
	if r, ok := resultOf(p.results, held.env); !ok || r.Err != nil {
		t.Fatalf("held environment = %+v (taken %v), want a decision once let go", r, ok)
	}
}

// A call that waits past the call timeout ends there, with nothing ended; the next pass
// decides the environment.
func TestADecisionWorkerCallEndsAtItsTimeout(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	held := f.certifiedAll(t, w, "dw-timeout")[0]
	w.CallTimeout = time.Second
	hold, holder := f.holdEnvironment(t, held.env)
	done := startPass(w)
	waiter := f.waitBehind(t, "delivery_request_certification", holder)
	var p passOutcome
	select {
	case p = <-done:
	case <-time.After(failAfter):
		t.Fatalf("the pass did not end in %s with a call timeout of %s", failAfter, w.CallTimeout)
	}
	if p.err != nil {
		t.Fatalf("pass: %v", p.err)
	}
	if r, ok := resultOf(p.results, held.env); !ok || !errors.Is(r.Err, context.DeadlineExceeded) {
		t.Fatalf("held environment = %+v (taken %v), want the call timeout", r, ok)
	}
	if err := hold.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.waitGone(t, waiter)
	f.ended(t, held.env, held.op, "in_flight", 0)
	wantPass(t, w, held.env, ports.DeliveryDecisionActivated)
	f.succeededOnce(t, held.env, held.op, held.rev)
}

// A pass reads every page of the environments, and leaves out an environment that is
// recovering from a restore.
func TestADecisionWorkerPassTakesEveryServingEnvironment(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	envs := f.certifiedAll(t, w, "dw-page-a", "dw-page-b", "dw-page-c")
	recovering, _, _ := f.newDeployed(t, "dw-page-recovering", "web")
	if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_environments SET recovery_mode = 'recovering'
		WHERE environment_uid = $1`, recovering.UID); err != nil {
		t.Fatal(err)
	}
	w.Batch = 1
	results, err := w.Pass(context.Background())
	if err != nil {
		t.Fatalf("pass: %v", err)
	}
	for _, c := range envs {
		if r, ok := resultOf(results, c.env); !ok || r.Decision.Outcome != ports.DeliveryDecisionActivated {
			t.Fatalf("environment %s = %+v (taken %v), want activated in the one pass", c.env.UID, r, ok)
		}
		f.succeededOnce(t, c.env, c.op, c.rev)
	}
	if r, ok := resultOf(results, recovering); ok {
		t.Fatalf("the pass took the recovering environment: %+v", r)
	}
}

// Start runs passes until its context is done.
func TestTheDecisionWorkerStartsPassesUntilItsContextIsDone(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, op, rev := f.certified(t, w, "dw-start")
	w.Interval = 10 * time.Millisecond
	ctx, stop := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		w.Start(ctx)
	}()
	bound := time.Now().Add(failAfter)
	for {
		if state, _ := f.operationState(t, env, op); state == "succeeded" {
			break
		}
		select {
		case <-stopped:
			t.Fatal("Start returned before its context was done")
		default:
		}
		if time.Now().After(bound) {
			t.Fatalf("no pass of Start decided %s in %s", env.UID, failAfter)
		}
	}
	stop()
	<-stopped
	f.succeededOnce(t, env, op, rev)
}
