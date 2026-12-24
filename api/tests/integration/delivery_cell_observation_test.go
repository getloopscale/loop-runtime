// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build integration

package integration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The cell's observation and the progress deadline of an environment's operation (#1094,
// plan section 4.5; formal/delivery/CellDeadlines.tla). A cell's agent opens each pass of
// its reporter with ObserveCell (the model's Connect and the time its report is taken),
// and every status of the pass carries the pass's session and report_seq (Send). The
// tests move time by moving the database's recorded instants back (elapse); every other
// write goes through the functions the gateway calls.

const (
	observationTimeout = 30 * time.Second
	progressBudget     = 25 * time.Second
)

type observationFixture struct {
	deliveryOutboxFixture
	reader *store.PostgresDeliveryOutbox // the request pool, with the test's budgets
	agent  *store.PostgresDeliveryOutbox // the worker pool, with the test's budgets
	// started is when the test began: the database's clock also runs between the test's
	// calls, so a consumed time is the time the test moved plus at most the time since.
	started time.Time
}

// observedCells are the cells the tests report from; their observations start empty.
var observedCells = []string{"cell-0", "cell-1"}

func newObservationFixture(t *testing.T) observationFixture {
	f := newDeliveryOutboxFixture(t)
	forget := func() {
		for _, q := range []string{
			`DELETE FROM delivery_cell_observation_sessions WHERE cell_id = ANY($1)`,
			`DELETE FROM delivery_cell_observations WHERE cell_id = ANY($1)`,
		} {
			if _, err := f.admin.Exec(context.Background(), q, observedCells); err != nil {
				t.Errorf("forget the observations: %q: %v", q, err)
			}
		}
	}
	forget()
	t.Cleanup(forget)
	settings := store.DeliveryDeadlineSettings{ObservationTimeout: observationTimeout, Progress: progressBudget}
	return observationFixture{
		deliveryOutboxFixture: f,
		reader:                &store.PostgresDeliveryOutbox{DB: f.request, Deadlines: settings},
		agent:                 &store.PostgresDeliveryOutbox{DB: &db.PgxAdapter{Pool: f.worker}, Deadlines: settings},
		started:               time.Now(),
	}
}

// consumedIs reports whether got is the time the test moved, want, plus no more than the
// real time the test has run.
func (f observationFixture) consumedIs(got, want time.Duration) bool {
	return got >= want && got <= want+time.Since(f.started)
}

// acked registers an environment in cell, delivers a revision and acknowledges it as uid:
// the environment is the cell's from then on.
func (f observationFixture) acked(t *testing.T, name, cell, uid string) ports.DeliveryEnvironment {
	t.Helper()
	env := f.environment(t, doutTenant, name, cell)
	f.acknowledge(t, ackOf(f.deliver(t, env, uuid.NewString(), name), uid, 1))
	return env
}

// observe opens report seq of session in cell, and wants it taken.
func (f observationFixture) observe(t *testing.T, cell, session string, seq int64) {
	t.Helper()
	if _, err := f.agent.ObserveCell(context.Background(), ports.CellReport{CellID: cell, SessionID: session, ReportSeq: seq}); err != nil {
		t.Fatalf("observe %s report %d of session %s: %v", cell, seq, session, err)
	}
}

// carry reports the environment's full status, at the revision the cell acknowledged, in
// report seq of session.
func (f observationFixture) carry(t *testing.T, env ports.DeliveryEnvironment, uid, session string, seq int64) {
	t.Helper()
	st := f.status(t, env, uid, f.version(t, env), f.cellState(t, env).AckedRevision, false)
	st.SessionID, st.ReportSeq = session, seq
	if _, err := f.agent.ReportStatus(context.Background(), st); err != nil {
		t.Fatalf("status of %s in report %d of session %s: %v", env.UID, seq, session, err)
	}
}

// elapse moves time on by d for cell: every instant the outbox recorded about the cell's
// reports and their counting goes back by d.
func (f observationFixture) elapse(t *testing.T, cell string, d time.Duration) {
	t.Helper()
	ctx := context.Background()
	for _, q := range []string{
		`UPDATE delivery_cell_observations SET reported_at = reported_at - $2::interval WHERE cell_id = $1`,
		`UPDATE delivery_cell_states SET progress_counted_at = progress_counted_at - $2::interval
			WHERE cell_id = $1 AND progress_counted_at IS NOT NULL`,
	} {
		if _, err := f.admin.Exec(ctx, q, cell, d.String()); err != nil {
			t.Fatalf("elapse %s for %s: %v", d, cell, err)
		}
	}
}

func (f observationFixture) progress(t *testing.T, env ports.DeliveryEnvironment) ports.DeliveryDeadline {
	t.Helper()
	d, err := f.reader.DeliveryDeadlines(asTenant(doutTenant), env.UID)
	if err != nil {
		t.Fatalf("deadlines of %s: %v", env.UID, err)
	}
	return d.Progress
}

func (f observationFixture) wantConsumed(t *testing.T, env ports.DeliveryEnvironment, want time.Duration, seq int64) {
	t.Helper()
	if p := f.progress(t, env); !f.consumedIs(p.Consumed, want) || p.LastCountedReportSeq != seq {
		t.Fatalf("progress of %s = %+v, want %s consumed (plus at most the test's %s), report %d last counted",
			env.UID, p, want, time.Since(f.started), seq)
	}
}

// CellDeadlines -without-carried: a report of the cell that leaves the environment out, or
// that says it could not observe it, moves neither its consumed time nor its last counted
// report.
func TestADeadlineIgnoresAReportWithoutTheEnvironment(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-carried", "cell-0", "uid-1")
	other := f.acked(t, "obs-carried-other", "cell-0", "uid-2")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.carry(t, env, "uid-1", s, 1)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 2)
	f.carry(t, other, "uid-2", s, 2)
	unavailable := ports.DeliveryStatus{CellID: "cell-0", EnvironmentUID: env.UID, SessionID: s, ReportSeq: 2,
		UnavailableReason: ports.DeliveryObservationReleaseMissing}
	if _, err := f.agent.ReportStatus(context.Background(), unavailable); err != nil {
		t.Fatalf("report the environment unobservable: %v", err)
	}
	f.wantConsumed(t, env, 0, 1)
	if p := f.progress(t, env); p.Decidable {
		t.Fatalf("progress = %+v: an environment its report said it could not observe is decidable", p)
	}
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 3)
	f.carry(t, env, "uid-1", s, 3)
	f.wantConsumed(t, env, 20*time.Second, 3)
}

// CellDeadlines -without-seq: a status of an earlier report, delivered again after a later
// one was counted, counts nothing, and leaves the reference where the later one put it.
func TestADeadlineCountsAReportOnce(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-once", "cell-0", "uid-1")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.carry(t, env, "uid-1", s, 1)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 2)
	f.carry(t, env, "uid-1", s, 2)
	f.wantConsumed(t, env, 10*time.Second, 2)
	f.carry(t, env, "uid-1", s, 1)
	f.carry(t, env, "uid-1", s, 2)
	f.wantConsumed(t, env, 10*time.Second, 2)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 3)
	f.carry(t, env, "uid-1", s, 3)
	f.wantConsumed(t, env, 20*time.Second, 3)
}

// CellDeadlines -without-session: once a new session opens, a late status of the ended one
// counts nothing and does not make the environment decidable in the new session, even
// when it names the same report number as the new session's latest.
func TestADeadlineIgnoresAReportOfAnEndedSession(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-session", "cell-0", "uid-1")
	old, current := uuid.NewString(), uuid.NewString()
	f.observe(t, "cell-0", old, 1)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", current, 1)
	f.carry(t, env, "uid-1", old, 1)
	f.wantConsumed(t, env, 0, 0)
	if p := f.progress(t, env); p.Decidable {
		t.Fatalf("progress = %+v: a status of the ended session made the environment decidable", p)
	}
}

// CellDeadlines -without-new-reference: the first report of a new session is a new
// reference; the time between the sessions is not consumed.
func TestADeadlineGivesNoCreditForTheGapOfAnInterruption(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-gap", "cell-0", "uid-1")
	first, second := uuid.NewString(), uuid.NewString()
	f.observe(t, "cell-0", first, 1)
	f.carry(t, env, "uid-1", first, 1)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", first, 2)
	f.carry(t, env, "uid-1", first, 2)
	f.elapse(t, "cell-0", 100*time.Second)
	f.observe(t, "cell-0", second, 1)
	f.carry(t, env, "uid-1", second, 1)
	f.wantConsumed(t, env, 10*time.Second, 1)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", second, 2)
	f.carry(t, env, "uid-1", second, 2)
	f.wantConsumed(t, env, 20*time.Second, 2)
}

// CellDeadlines -without-observed: a deadline already spent does not expire while the
// cell's reports have stopped for longer than the observation timeout, and expires again
// once the cell reports the environment.
func TestNoDecisionWhileTheCellIsUnknown(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-unknown", "cell-0", "uid-1")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.carry(t, env, "uid-1", s, 1)
	f.elapse(t, "cell-0", progressBudget)
	f.observe(t, "cell-0", s, 2)
	f.carry(t, env, "uid-1", s, 2)
	if p := f.progress(t, env); !p.Expired {
		t.Fatalf("progress = %+v, want expired after %s", p, progressBudget)
	}
	f.elapse(t, "cell-0", observationTimeout+time.Second)
	if o, err := f.reader.CellObservation(context.Background(), "cell-0"); err != nil || o.State != ports.CellObservationUnknown {
		t.Fatalf("observation of cell-0 = %+v, %v; want unknown", o, err)
	}
	if p := f.progress(t, env); p.Expired || p.Decidable {
		t.Fatalf("progress = %+v: it expired while the cell is unknown", p)
	}
	f.observe(t, "cell-0", s, 3)
	f.carry(t, env, "uid-1", s, 3)
	if p := f.progress(t, env); !p.Expired || !f.consumedIs(p.Consumed, progressBudget) {
		t.Fatalf("progress = %+v, want expired with %s consumed: the silence after report 2 is not charged", p, progressBudget)
	}
}

// CellDeadlines -without-env-observed: after a new session, an environment the cell
// acknowledged but has not reported in it is not decided, and another environment of the
// same cell is. An environment assigned to the cell whose command the cell never
// acknowledged leaves the cell observed.
func TestAnEnvironmentConfirmedButNotReportedIsNotDecided(t *testing.T) {
	f := newObservationFixture(t)
	quiet := f.acked(t, "obs-quiet", "cell-0", "uid-1")
	reported := f.acked(t, "obs-reported", "cell-0", "uid-2")
	assigned := f.environment(t, doutTenant, "obs-assigned", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, assigned, uuid.NewString(), "assigned"))
	first, second := uuid.NewString(), uuid.NewString()
	f.observe(t, "cell-0", first, 1)
	f.carry(t, quiet, "uid-1", first, 1)
	f.carry(t, reported, "uid-2", first, 1)
	f.elapse(t, "cell-0", progressBudget)
	f.observe(t, "cell-0", first, 2)
	f.carry(t, quiet, "uid-1", first, 2)
	f.carry(t, reported, "uid-2", first, 2)
	f.observe(t, "cell-0", second, 1)
	f.carry(t, reported, "uid-2", second, 1)

	if o, err := f.reader.CellObservation(context.Background(), "cell-0"); err != nil || o.State != ports.CellObservationAvailable || o.Session != 2 {
		t.Fatalf("observation of cell-0 = %+v, %v; want available in its second session", o, err)
	}
	if p := f.progress(t, quiet); p.Decidable || p.Expired {
		t.Fatalf("progress of the environment not reported in the session = %+v, want neither decidable nor expired", p)
	}
	if p := f.progress(t, reported); !p.Decidable || !p.Expired {
		t.Fatalf("progress of the environment reported in the session = %+v, want decidable and expired", p)
	}
}

// CellDeadlines -without-per-cell: with one cell unknown, an environment of another cell
// is decided.
func TestACellDownHoldsNoOtherCellBack(t *testing.T) {
	f := newObservationFixture(t)
	up := f.acked(t, "obs-up", "cell-0", "uid-1")
	down := f.acked(t, "obs-down", "cell-1", "uid-2")
	s0, s1 := uuid.NewString(), uuid.NewString()
	f.observe(t, "cell-1", s1, 1)
	f.carry(t, down, "uid-2", s1, 1)
	f.elapse(t, "cell-1", observationTimeout+time.Second)
	f.observe(t, "cell-0", s0, 1)
	f.carry(t, up, "uid-1", s0, 1)
	f.elapse(t, "cell-0", progressBudget)
	f.observe(t, "cell-0", s0, 2)
	f.carry(t, up, "uid-1", s0, 2)
	if p := f.progress(t, up); !p.Expired {
		t.Fatalf("progress of cell-0's environment = %+v, want expired while cell-1 is unknown", p)
	}
}

// A report older than the session's latest, or of a session already replaced, is refused
// as stale; the same report again changes nothing.
func TestTheCellsReportsMoveForwardWithinASession(t *testing.T) {
	f := newObservationFixture(t)
	old, current := uuid.NewString(), uuid.NewString()
	f.observe(t, "cell-0", old, 1)
	f.observe(t, "cell-0", old, 3)
	f.observe(t, "cell-0", current, 2)
	f.observe(t, "cell-0", current, 2)
	for _, r := range []ports.CellReport{
		{CellID: "cell-0", SessionID: current, ReportSeq: 1},
		{CellID: "cell-0", SessionID: old, ReportSeq: 4},
	} {
		outcome, err := f.agent.ObserveCell(context.Background(), r)
		if err != nil || outcome != ports.CellReportStale {
			t.Fatalf("report %+v: %s, %v; want stale", r, outcome, err)
		}
	}
	if o, err := f.reader.CellObservation(context.Background(), "cell-0"); err != nil || o.Session != 2 || o.ReportSeq != 2 {
		t.Fatalf("observation of cell-0 = %+v, %v; want session 2 at report 2", o, err)
	}
}

// CellDeadlines -without-observed, on the status's side: a status that arrives after its
// report went older than the observation timeout counts nothing, though its report is
// still the session's latest. The time before it is not charged later either: the next
// report opens a new session.
func TestADeadlineIgnoresAStatusThatArrivesAfterTheCellWentSilent(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-late", "cell-0", "uid-1")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.carry(t, env, "uid-1", s, 1)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 2)
	f.elapse(t, "cell-0", observationTimeout+time.Second)
	f.carry(t, env, "uid-1", s, 2)
	f.wantConsumed(t, env, 0, 1)
	f.observe(t, "cell-0", s, 3)
	f.carry(t, env, "uid-1", s, 3)
	f.wantConsumed(t, env, 0, 3)
}

// The deadline is the operation's: once the next operation is in flight, the time counted
// for the one before is not its, and it counts from the next report on.
func TestADeadlineStartsAgainForTheNextOperation(t *testing.T) {
	f := newObservationFixture(t)
	env := f.environment(t, doutTenant, "obs-next", "cell-0")
	first := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, first, "first"), "uid-1", 1))
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.carry(t, env, "uid-1", s, 1)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 2)
	f.carry(t, env, "uid-1", s, 2)
	f.wantConsumed(t, env, 10*time.Second, 2)

	f.settle(t, doutTenant, env, first)
	f.acknowledge(t, ackOf(f.deliver(t, env, uuid.NewString(), "second"), "uid-1", 2))
	if p := f.progress(t, env); p.Consumed != 0 {
		t.Fatalf("progress of the next operation = %+v before any report of it, want nothing consumed", p)
	}
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 3)
	f.carry(t, env, "uid-1", s, 3)
	f.wantConsumed(t, env, 0, 3)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 4)
	f.carry(t, env, "uid-1", s, 4)
	f.wantConsumed(t, env, 10*time.Second, 4)
}

// The database's clock may step back between two reports: the deadline then counts no
// time for them, and never runs backward.
func TestADeadlineNeverRunsBackwardWhenTheClockSteps(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-step", "cell-0", "uid-1")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.carry(t, env, "uid-1", s, 1)
	// The clock steps back 10 seconds: what it recorded is 10 seconds ahead of it.
	if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_cell_states
		SET progress_counted_at = progress_counted_at + interval '10 seconds' WHERE environment_uid = $1`, env.UID); err != nil {
		t.Fatal(err)
	}
	f.observe(t, "cell-0", s, 2)
	f.carry(t, env, "uid-1", s, 2)
	f.wantConsumed(t, env, 0, 2)
}

// CellDeadlines -without-seq, late: a status of an earlier report that arrives after a
// later report opened counts nothing, though nothing was counted since: it did not see
// the time up to the later report.
func TestADeadlineIgnoresALateStatusOfAnEarlierReport(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-late-seq", "cell-0", "uid-1")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.carry(t, env, "uid-1", s, 1)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 2)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 3)
	f.carry(t, env, "uid-1", s, 2)
	f.wantConsumed(t, env, 0, 1)
}

// A late report that the environment could not be observed, of a session already
// replaced, is refused as stale and leaves the environment decidable in the new session.
func TestALateUnavailableStatusOfAnEndedSessionChangesNothing(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-late-unavailable", "cell-0", "uid-1")
	old, current := uuid.NewString(), uuid.NewString()
	f.observe(t, "cell-0", old, 1)
	f.carry(t, env, "uid-1", old, 1)
	f.observe(t, "cell-0", current, 1)
	f.carry(t, env, "uid-1", current, 1)
	late := ports.DeliveryStatus{CellID: "cell-0", EnvironmentUID: env.UID, SessionID: old, ReportSeq: 1,
		UnavailableReason: ports.DeliveryObservationReadFailed}
	if _, err := f.agent.ReportStatus(context.Background(), late); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("late unavailable status of the ended session: %v, want ErrDeliveryStatusStale", err)
	}
	if p := f.progress(t, env); !p.Decidable {
		t.Fatalf("progress = %+v: a late report of the ended session made the environment undecidable", p)
	}
}

// An environment the cell never acknowledged is not the cell's: a report that it could
// not be observed is refused as stale.
func TestAnUnavailableStatusOfAnEnvironmentNotAcknowledgedIsStale(t *testing.T) {
	f := newObservationFixture(t)
	assigned := f.environment(t, doutTenant, "obs-unacked", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, assigned, uuid.NewString(), "assigned"))
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	st := ports.DeliveryStatus{CellID: "cell-0", EnvironmentUID: assigned.UID, SessionID: s, ReportSeq: 1,
		UnavailableReason: ports.DeliveryObservationReleaseMissing}
	if _, err := f.agent.ReportStatus(context.Background(), st); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("unavailable status of an environment the cell never acknowledged: %v, want ErrDeliveryStatusStale", err)
	}
}

// The components are part of the status: a status whose components changed is accepted
// and moves the version, and the same components again are unchanged.
func TestAStatusWhoseComponentsChangedIsAccepted(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-components", "cell-0", "uid-1")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.carry(t, env, "uid-1", s, 1)
	st := f.status(t, env, "uid-1", f.version(t, env), 1, false)
	st.SessionID, st.ReportSeq = s, 1
	st.Components = []ports.DeliveryComponent{{Name: "web", Role: "server-direct", Epoch: 1, Revision: 1, Generation: 1, State: "Ready", Reason: "Available"}}
	for i, want := range []bool{true, false} {
		if i == 1 {
			st.Version = f.version(t, env)
		}
		changed, err := f.agent.ReportStatus(context.Background(), st)
		if err != nil || changed != want {
			t.Fatalf("status %d with the components: changed %v, %v; want changed %v", i, changed, err, want)
		}
	}
}
