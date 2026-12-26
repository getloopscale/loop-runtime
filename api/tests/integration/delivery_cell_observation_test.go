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

	"github.com/jackc/pgx/v5/pgconn"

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
		agent: &store.PostgresDeliveryOutbox{DB: &db.PgxAdapter{Pool: f.worker}, Deadlines: settings,
			Announcer: deliveryAnnouncer(f.worker)},
		started: time.Now(),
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
		`UPDATE delivery_cell_observations SET reported_at = reported_at - $2::interval, seen_at = seen_at - $2::interval,
			clock_high_water = clock_high_water - $2::interval WHERE cell_id = $1`,
		`UPDATE delivery_cell_states SET progress_counted_at = progress_counted_at - $2::interval
			WHERE cell_id = $1 AND progress_counted_at IS NOT NULL`,
	} {
		if _, err := f.admin.Exec(ctx, q, cell, d.String()); err != nil {
			t.Fatalf("elapse %s for %s: %v", d, cell, err)
		}
	}
}

// unavailable reports that the environment could not be observed in report seq of
// session, and wants it taken.
func (f observationFixture) unavailable(t *testing.T, env ports.DeliveryEnvironment, session string, seq int64) {
	t.Helper()
	st := ports.DeliveryStatus{CellID: env.CellID, EnvironmentUID: env.UID, SessionID: session, ReportSeq: seq,
		UnavailableReason: ports.DeliveryObservationReadFailed}
	if _, err := f.agent.ReportStatus(context.Background(), st); err != nil {
		t.Fatalf("report %s unobservable in report %d of session %s: %v", env.UID, seq, session, err)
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

// CellDeadlines -without-carried and -without-unavailable-reset-credit: a report of the
// cell that leaves the environment out, or that says it could not observe it, moves
// neither its consumed time nor its last counted report. A report that it could not
// observe it ends the interval: the next report that carries it is a new reference.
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
	f.wantConsumed(t, env, 0, 3)
	if p := f.progress(t, env); !p.Decidable {
		t.Fatalf("progress = %+v: the environment is not decidable once a report carried it again", p)
	}
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 4)
	f.carry(t, env, "uid-1", s, 4)
	f.wantConsumed(t, env, 10*time.Second, 4)
}

// CellDeadlines -without-seq: a status of an earlier report, delivered again after a later
// one was counted, is stale (000107), counts nothing, and leaves the reference where the
// later one put it.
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
	late := f.status(t, env, "uid-1", f.version(t, env), f.cellState(t, env).AckedRevision, false)
	late.SessionID, late.ReportSeq = s, 1
	if err := f.reportErr(late); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("a status of report 1 after report 2 counted: %v, want ErrDeliveryStatusStale", err)
	}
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
	again, err := f.agent.ObserveCell(context.Background(), ports.CellReport{CellID: "cell-0", SessionID: current, ReportSeq: 2})
	if err != nil || again != ports.CellReportUnchanged {
		t.Fatalf("the session's latest report again: %s, %v; want unchanged", again, err)
	}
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
// time for them, and never runs backward; the cell stays observed.
func TestADeadlineNeverRunsBackwardWhenTheClockSteps(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-step", "cell-0", "uid-1")
	dark := f.acked(t, "obs-step-dark", "cell-0", "uid-2")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.carry(t, env, "uid-1", s, 1)
	// The clock steps back 10 seconds: what it recorded is 10 seconds ahead of it.
	f.elapse(t, "cell-0", -10*time.Second)
	f.observe(t, "cell-0", s, 2)
	f.carry(t, env, "uid-1", s, 2)
	f.wantConsumed(t, env, 0, 2)
	unavailable := ports.DeliveryStatus{CellID: "cell-0", EnvironmentUID: dark.UID, SessionID: s, ReportSeq: 2,
		UnavailableReason: ports.DeliveryObservationReadFailed}
	if _, err := f.agent.ReportStatus(context.Background(), unavailable); err != nil {
		t.Fatalf("report an environment unobservable after the step: %v", err)
	}
	if o, err := f.reader.CellObservation(context.Background(), "cell-0"); err != nil || o.State != ports.CellObservationAvailable || o.Session != 1 {
		t.Fatalf("observation of cell-0 = %+v, %v; want available in its first session", o, err)
	}
	if d, err := f.reader.DeliveryDeadlines(asTenant(doutTenant), env.UID); err != nil || d.Observation.Expired || d.Observation.Consumed != 0 {
		t.Fatalf("observation deadline while the clock is behind the cell's latest message = %+v, %v; want nothing consumed", d.Observation, err)
	}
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

// outboxWithTimeout is the worker pool's outbox with another observation timeout.
func (f observationFixture) outboxWithTimeout(timeout time.Duration) *store.PostgresDeliveryOutbox {
	return &store.PostgresDeliveryOutbox{DB: &db.PgxAdapter{Pool: f.worker},
		Deadlines: store.DeliveryDeadlineSettings{ObservationTimeout: timeout, Progress: progressBudget},
		Announcer: deliveryAnnouncer(f.worker)}
}

// CellDeadlines -without-op and -without-op-decidable: once the next operation is in
// flight, a status at the revision of the one before counts nothing for it and does not
// make it decidable, until the cell acknowledges the next operation's revision.
func TestADeadlineCountsOnlyTheOperationTheCellAcknowledged(t *testing.T) {
	f := newObservationFixture(t)
	env := f.environment(t, doutTenant, "obs-unacked-op", "cell-0")
	first := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, first, "first"), "uid-1", 1))
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.carry(t, env, "uid-1", s, 1)
	f.settle(t, doutTenant, env, first)
	next := f.deliver(t, env, uuid.NewString(), "second")
	if p := f.progress(t, env); p.LastCountedReportSeq != 0 {
		t.Fatalf("progress of the next operation = %+v, want no report counted for it", p)
	}
	for seq := int64(2); seq <= 3; seq++ {
		f.elapse(t, "cell-0", 10*time.Second)
		f.observe(t, "cell-0", s, seq)
		f.carry(t, env, "uid-1", s, seq)
		if p := f.progress(t, env); p.Consumed != 0 || p.Decidable || p.Expired {
			t.Fatalf("progress of the operation the cell has not acknowledged = %+v after report %d, want nothing consumed and undecidable", p, seq)
		}
	}
	f.acknowledge(t, ackOf(next, "uid-1", 1))
	f.observe(t, "cell-0", s, 4)
	f.carry(t, env, "uid-1", s, 4)
	f.wantConsumed(t, env, 0, 4)
	if p := f.progress(t, env); !p.Decidable {
		t.Fatalf("progress = %+v: the acknowledged operation is not decidable once a report carried it", p)
	}
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 5)
	f.carry(t, env, "uid-1", s, 5)
	f.wantConsumed(t, env, 10*time.Second, 5)
}

// The instant of a report is read once the cell's row is held: a report that waited for
// the lock past the observation timeout opens the next session.
func TestAReportThatWaitedPastTheTimeoutOpensTheNextSession(t *testing.T) {
	f := newObservationFixture(t)
	s := uuid.NewString()
	ctx := context.Background()
	brief := f.outboxWithTimeout(time.Second)
	if _, err := brief.ObserveCell(ctx, ports.CellReport{CellID: "cell-0", SessionID: s, ReportSeq: 1}); err != nil {
		t.Fatal(err)
	}
	tx, pid := f.beginAdmin(t)
	if _, err := tx.Exec(ctx, `SELECT 1 FROM delivery_cell_observations WHERE cell_id = 'cell-0' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var outcome ports.CellReportOutcome
	var err error
	go func() {
		defer close(done)
		outcome, err = brief.ObserveCell(ctx, ports.CellReport{CellID: "cell-0", SessionID: s, ReportSeq: 2})
	}()
	waitBlockedCountBehind(t, f.admin, pid, 1)
	// While the report waits, the cell's latest message reaches the timeout.
	var waited time.Time
	if err := tx.QueryRow(ctx, `UPDATE delivery_cell_observations
		SET reported_at = clock_timestamp() - interval '1 second', seen_at = clock_timestamp() - interval '1 second'
		WHERE cell_id = 'cell-0' RETURNING clock_timestamp()`).Scan(&waited); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if err != nil || outcome != ports.CellReportOpened {
		t.Fatalf("report 2 after waiting past the timeout: %s, %v; want opened", outcome, err)
	}
	if o, err := f.reader.CellObservation(ctx, "cell-0"); err != nil || !o.ReportedAt.After(waited) {
		t.Fatalf("observation of cell-0 = %+v, %v; want report 2 taken after its wait ended, past %s", o, err, waited)
	}
}

// Two first reports of a cell at once: one opens the first session and the other, of
// another session ID, opens the second, with no error.
func TestTwoFirstReportsAtOnceOpenTwoSessions(t *testing.T) {
	f := newObservationFixture(t)
	ctx := context.Background()
	tx, pid := f.beginWorker(t)
	if _, err := tx.Exec(ctx, `SELECT delivery_observe_cell('cell-0', $1::uuid, 1, 30)`, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var outcome ports.CellReportOutcome
	var err error
	go func() {
		defer close(done)
		outcome, err = f.agent.ObserveCell(ctx, ports.CellReport{CellID: "cell-0", SessionID: uuid.NewString(), ReportSeq: 1})
	}()
	waitBlockedCountBehind(t, f.admin, pid, 1)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if err != nil || outcome != ports.CellReportOpened {
		t.Fatalf("the second first report: %s, %v; want opened", outcome, err)
	}
	if o, err := f.reader.CellObservation(ctx, "cell-0"); err != nil || o.Session != 2 {
		t.Fatalf("observation of cell-0 = %+v, %v; want its second session", o, err)
	}
}

// A pass that takes longer than the observation timeout keeps the cell observed while its
// statuses, or its reports that an environment could not be observed, keep coming: the
// cell stays available and its environments decidable, and the next report of the
// session is taken, with its slice counted from the report before.
func TestAPassThatKeepsReportingKeepsTheCellObserved(t *testing.T) {
	for name, renew := range map[string]func(t *testing.T, f observationFixture, env ports.DeliveryEnvironment, s string){
		"status": func(t *testing.T, f observationFixture, env ports.DeliveryEnvironment, s string) {
			f.carry(t, env, "uid-1", s, 1)
		},
		"unavailable": func(t *testing.T, f observationFixture, env ports.DeliveryEnvironment, s string) {
			f.unavailable(t, env, s, 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newObservationFixture(t)
			env := f.acked(t, "obs-pass-"+name, "cell-0", "uid-1")
			other := f.acked(t, "obs-pass-other-"+name, "cell-0", "uid-2")
			ctx := context.Background()
			available := func(after string) {
				t.Helper()
				if o, err := f.reader.CellObservation(ctx, "cell-0"); err != nil || o.State != ports.CellObservationAvailable || o.Session != 1 {
					t.Fatalf("observation of cell-0 %s = %+v, %v; want available in its first session", after, o, err)
				}
			}
			// A session of a 15 second timeout.
			short := f.outboxWithTimeout(15 * time.Second)
			s := uuid.NewString()
			if _, err := short.ObserveCell(ctx, ports.CellReport{CellID: "cell-0", SessionID: s, ReportSeq: 1}); err != nil {
				t.Fatal(err)
			}
			f.carry(t, other, "uid-2", s, 1)
			// 10 and 20 seconds into the pass, a message of report 1: past report 1's
			// timeout, the cell is observed and the environment the pass carried decidable.
			f.elapse(t, "cell-0", 10*time.Second)
			renew(t, f, env, s)
			f.elapse(t, "cell-0", 10*time.Second)
			available("10 seconds after a message, 20 after report 1")
			if p := f.progress(t, other); !p.Decidable {
				t.Fatalf("progress of the environment the pass carried = %+v, want decidable", p)
			}
			renew(t, f, env, s)
			f.elapse(t, "cell-0", 10*time.Second)
			available("10 seconds after the last message, 30 after report 1")
			if _, err := short.ObserveCell(ctx, ports.CellReport{CellID: "cell-0", SessionID: s, ReportSeq: 2}); err != nil {
				t.Fatal(err)
			}
			available("after report 2")
			f.carry(t, other, "uid-2", s, 2)
			f.wantConsumed(t, other, 30*time.Second, 2)
		})
	}
}

// A report that the environment could not be observed, sent after the cell went silent,
// does not make the cell observed again.
func TestAnUnavailableReportAfterTheTimeoutKeepsTheCellUnknown(t *testing.T) {
	for name, timeout := range map[string]time.Duration{"the default": observationTimeout, "a short": 15 * time.Second} {
		t.Run(name, func(t *testing.T) {
			f := newObservationFixture(t)
			env := f.acked(t, "obs-unavailable-silent-"+strings.ReplaceAll(name, " ", "-"), "cell-0", "uid-1")
			s := uuid.NewString()
			if _, err := f.outboxWithTimeout(timeout).ObserveCell(context.Background(), ports.CellReport{CellID: "cell-0", SessionID: s, ReportSeq: 1}); err != nil {
				t.Fatal(err)
			}
			// Past the session's timeout, and within the reader's 30 seconds for the short one.
			f.elapse(t, "cell-0", timeout+5*time.Second)
			f.unavailable(t, env, s, 1)
			if o, err := f.reader.CellObservation(context.Background(), "cell-0"); err != nil || o.State != ports.CellObservationUnknown {
				t.Fatalf("observation of cell-0 = %+v, %v; want unknown", o, err)
			}
		})
	}
}

// A report that an environment could not be observed, older than the session's latest, is
// stale and leaves the environment decidable.
func TestALateUnavailableStatusOfAnEarlierReportIsStale(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-late-unavailable-seq", "cell-0", "uid-1")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.observe(t, "cell-0", s, 2)
	f.carry(t, env, "uid-1", s, 2)
	late := ports.DeliveryStatus{CellID: "cell-0", EnvironmentUID: env.UID, SessionID: s, ReportSeq: 1,
		UnavailableReason: ports.DeliveryObservationReadFailed}
	if _, err := f.agent.ReportStatus(context.Background(), late); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("unavailable status of report 1 after report 2: %v, want ErrDeliveryStatusStale", err)
	}
	if p := f.progress(t, env); !p.Decidable {
		t.Fatalf("progress = %+v: a late report of an earlier report made the environment undecidable", p)
	}
}

// The observation deadline is the time since the cell's latest message: it runs out past
// the observation timeout, and a cell that never reported has none left.
func TestTheObservationDeadlineIsTheTimeSinceTheCellsLatestMessage(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-observation", "cell-0", "uid-1")
	deadline := func() ports.DeliveryDeadline {
		t.Helper()
		d, err := f.reader.DeliveryDeadlines(asTenant(doutTenant), env.UID)
		if err != nil {
			t.Fatalf("deadlines of %s: %v", env.UID, err)
		}
		return d.Observation
	}
	if o := deadline(); !o.Expired || !o.Decidable || o.Budget != observationTimeout {
		t.Fatalf("observation deadline of a cell that never reported = %+v, want expired", o)
	}
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.elapse(t, "cell-0", 10*time.Second)
	if o := deadline(); o.Expired || !f.consumedIs(o.Consumed, 10*time.Second) {
		t.Fatalf("observation deadline 10 seconds after the latest message = %+v, want 10s consumed", o)
	}
	f.elapse(t, "cell-0", observationTimeout)
	if o := deadline(); !o.Expired {
		t.Fatalf("observation deadline past the timeout = %+v, want expired", o)
	}
}

// The components go with the status they came in: the cell's state returns them, the
// acknowledgement of the next revision drops them with the status, and no row holds
// components without a status.
func TestTheComponentsGoWithTheirStatus(t *testing.T) {
	f := newObservationFixture(t)
	env := f.environment(t, doutTenant, "obs-components-ack", "cell-0")
	first := uuid.NewString()
	f.acknowledge(t, ackOf(f.deliver(t, env, first, "first"), "uid-1", 1))
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	st := f.status(t, env, "uid-1", f.version(t, env), 1, false)
	st.SessionID, st.ReportSeq = s, 1
	want := []ports.DeliveryComponent{{Name: "web", Role: "server-direct", Epoch: 1, Revision: 1, Generation: 1, State: "Ready", Reason: "Available"}}
	st.Components = want
	if _, err := f.agent.ReportStatus(context.Background(), st); err != nil {
		t.Fatalf("status with components: %v", err)
	}
	if got := f.cellState(t, env); got.Status == nil || len(got.Status.Components) != 1 || got.Status.Components[0] != want[0] {
		t.Fatalf("cell state = %+v, want the status with its components %+v", got, want)
	}
	f.settle(t, doutTenant, env, first)
	f.acknowledge(t, ackOf(f.deliver(t, env, uuid.NewString(), "second"), "uid-1", 1))
	if got := f.cellState(t, env); got.Status != nil {
		t.Fatalf("cell state after the next acknowledgement = %+v, want no status", got)
	}
	_, err := f.admin.Exec(context.Background(), `UPDATE delivery_cell_states SET status_components = '[]' WHERE environment_uid = $1`, env.UID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.ConstraintName != "delivery_cell_states_components_with_status" {
		t.Fatalf("components without a status: %v, want delivery_cell_states_components_with_status refused", err)
	}
}

// The first slice of an operation starts at its first status, after the cell
// acknowledged it: a report the cell opened before the acknowledgement gives it no time
// from before.
func TestADeadlineStartsAtTheFirstStatusAfterTheAcknowledgement(t *testing.T) {
	f := newObservationFixture(t)
	env := f.environment(t, doutTenant, "obs-before-ack", "cell-0")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.elapse(t, "cell-0", 19*time.Second)
	f.acknowledge(t, ackOf(f.deliver(t, env, uuid.NewString(), "first"), "uid-1", 1))
	f.carry(t, env, "uid-1", s, 1)
	f.carry(t, env, "uid-1", s, 1)
	f.wantConsumed(t, env, 0, 1)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 2)
	f.carry(t, env, "uid-1", s, 2)
	f.wantConsumed(t, env, 10*time.Second, 2)
}

// CellDeadlines' Blinds: a report that the environment could not be observed, later than
// the last report counted for it, ends the interval even when it arrives after a later
// report opened.
func TestALateUnavailableReportOfAReportNotCountedEndsTheInterval(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-late-dark", "cell-0", "uid-1")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.carry(t, env, "uid-1", s, 1)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 2)
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 3)
	f.unavailable(t, env, s, 2)
	if p := f.progress(t, env); p.Decidable {
		t.Fatalf("progress = %+v: decidable after report 2 said the environment could not be observed", p)
	}
	f.carry(t, env, "uid-1", s, 3)
	f.wantConsumed(t, env, 0, 3)
	if p := f.progress(t, env); !p.Decidable {
		t.Fatalf("progress = %+v: report 3 carried the environment after report 2 said it could not be observed", p)
	}
}

// A report that said the environment could not be observed holds it back for that whole
// report: a full status of the same report, or of an earlier one, counts nothing, and a
// later unavailable report of an earlier one does not lift it.
func TestAReportThatSaidUnavailableCountsNoFullStatus(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-dark-same", "cell-0", "uid-1")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.observe(t, "cell-0", s, 2)
	f.observe(t, "cell-0", s, 3)
	f.unavailable(t, env, s, 3)
	f.unavailable(t, env, s, 2)
	f.carry(t, env, "uid-1", s, 3)
	if p := f.progress(t, env); p.Decidable || p.LastCountedReportSeq != 0 {
		t.Fatalf("progress = %+v: a full status of the report that said unavailable counted", p)
	}
	f.observe(t, "cell-0", s, 4)
	f.carry(t, env, "uid-1", s, 4)
	if p := f.progress(t, env); !p.Decidable || p.LastCountedReportSeq != 4 {
		t.Fatalf("progress = %+v: the next report that carried the environment did not count", p)
	}
}

// A report that the environment could not be observed, of a report the cell has not
// opened yet, is stale.
func TestAnUnavailableReportOfAReportNotOpenedIsStale(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-dark-ahead", "cell-0", "uid-1")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.carry(t, env, "uid-1", s, 1)
	ahead := ports.DeliveryStatus{CellID: "cell-0", EnvironmentUID: env.UID, SessionID: s, ReportSeq: 2,
		UnavailableReason: ports.DeliveryObservationReadFailed}
	if _, err := f.agent.ReportStatus(context.Background(), ahead); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("unavailable status of report 2 before it opened: %v, want ErrDeliveryStatusStale", err)
	}
	if p := f.progress(t, env); !p.Decidable {
		t.Fatalf("progress = %+v: a report not opened yet made the environment undecidable", p)
	}
}

// The observation timeout is the session's, set when it opened: a later call naming a
// longer one does not keep a session its own timeout ended.
func TestTheObservationTimeoutIsTheSessions(t *testing.T) {
	f := newObservationFixture(t)
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.elapse(t, "cell-0", observationTimeout+10*time.Second)
	outcome, err := f.outboxWithTimeout(2*observationTimeout).ObserveCell(context.Background(), ports.CellReport{CellID: "cell-0", SessionID: s, ReportSeq: 2})
	if err != nil || outcome != ports.CellReportOpened {
		t.Fatalf("report 2 past the session's timeout, naming a longer one: %s, %v; want opened", outcome, err)
	}
	if o, err := f.reader.CellObservation(context.Background(), "cell-0"); err != nil || o.Session != 2 {
		t.Fatalf("observation of cell-0 = %+v, %v; want its second session", o, err)
	}
	// The second session opened with the longer timeout, and keeps it; a session a new
	// session ID opens takes the timeout that report names.
	f.elapse(t, "cell-0", observationTimeout+10*time.Second)
	if outcome, err := f.agent.ObserveCell(context.Background(), ports.CellReport{CellID: "cell-0", SessionID: s, ReportSeq: 3}); err != nil || outcome != ports.CellReportTaken {
		t.Fatalf("report 3 within the second session's timeout: %s, %v; want taken", outcome, err)
	}
	next := uuid.NewString()
	if outcome, err := f.outboxWithTimeout(3*observationTimeout).ObserveCell(context.Background(), ports.CellReport{CellID: "cell-0", SessionID: next, ReportSeq: 1}); err != nil || outcome != ports.CellReportOpened {
		t.Fatalf("report 1 of a new session ID: %s, %v; want opened", outcome, err)
	}
	f.elapse(t, "cell-0", 2*observationTimeout+10*time.Second)
	if outcome, err := f.agent.ObserveCell(context.Background(), ports.CellReport{CellID: "cell-0", SessionID: next, ReportSeq: 2}); err != nil || outcome != ports.CellReportTaken {
		t.Fatalf("report 2 within the new session's timeout: %s, %v; want taken", outcome, err)
	}
	// A report of a running session naming a shorter timeout keeps the session's.
	f.elapse(t, "cell-0", 10*time.Second)
	if outcome, err := f.outboxWithTimeout(observationTimeout/2).ObserveCell(context.Background(), ports.CellReport{CellID: "cell-0", SessionID: next, ReportSeq: 3}); err != nil || outcome != ports.CellReportTaken {
		t.Fatalf("report 3 naming a shorter timeout: %s, %v; want taken", outcome, err)
	}
	f.elapse(t, "cell-0", observationTimeout+10*time.Second)
	if o, err := f.reader.CellObservation(context.Background(), "cell-0"); err != nil || o.State != ports.CellObservationAvailable {
		t.Fatalf("observation of cell-0 within the session's own timeout = %+v, %v; want available", o, err)
	}
}

// Readers judge a session by its own timeout, not by theirs: a session of a 15 second
// timeout is unknown after 20 seconds, its environments undecidable, and its
// observation deadline is 15 seconds.
func TestReadersJudgeASessionByItsTimeout(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-session-timeout", "cell-0", "uid-1")
	s := uuid.NewString()
	ctx := context.Background()
	if _, err := f.outboxWithTimeout(15*time.Second).ObserveCell(ctx, ports.CellReport{CellID: "cell-0", SessionID: s, ReportSeq: 1}); err != nil {
		t.Fatal(err)
	}
	f.carry(t, env, "uid-1", s, 1)
	f.elapse(t, "cell-0", 20*time.Second)
	if o, err := f.reader.CellObservation(ctx, "cell-0"); err != nil || o.State != ports.CellObservationUnknown {
		t.Fatalf("observation of cell-0 20 seconds into a 15 second session = %+v, %v; want unknown", o, err)
	}
	d, err := f.reader.DeliveryDeadlines(asTenant(doutTenant), env.UID)
	if err != nil || d.Progress.Decidable || d.Observation.Budget != 15*time.Second || !d.Observation.Expired {
		t.Fatalf("deadlines = %+v, %v; want progress undecidable and the observation's 15 seconds run out", d, err)
	}
	// A status that arrives then is past the session's timeout: it keeps nothing observed.
	f.carry(t, env, "uid-1", s, 1)
	if o, err := f.reader.CellObservation(ctx, "cell-0"); err != nil || o.State != ports.CellObservationUnknown {
		t.Fatalf("observation of cell-0 after a status past the session's timeout = %+v, %v; want unknown", o, err)
	}
}

// unavailableFor reports that the environment could not be observed in report seq of
// session, for reason, and returns what the outbox answered.
func (f observationFixture) unavailableFor(env ports.DeliveryEnvironment, session string, seq int64, reason ports.DeliveryObservationReason) error {
	st := ports.DeliveryStatus{CellID: env.CellID, EnvironmentUID: env.UID, SessionID: session, ReportSeq: seq, UnavailableReason: reason}
	_, err := f.agent.ReportStatus(context.Background(), st)
	return err
}

// The last report counted for an environment stays once a later report said it could not
// be observed: an unavailable report of an earlier report is still stale, and keeps
// neither the cell observed nor another environment's interval going.
func TestTheLastCountedReportOutlivesAnUnavailableReport(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-counted-outlives", "cell-0", "uid-1")
	other := f.acked(t, "obs-counted-outlives-other", "cell-0", "uid-2")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.carry(t, other, "uid-2", s, 1)
	f.elapse(t, "cell-0", 5*time.Second)
	f.observe(t, "cell-0", s, 2)
	f.carry(t, env, "uid-1", s, 2)
	f.carry(t, other, "uid-2", s, 2)
	f.elapse(t, "cell-0", 5*time.Second)
	f.observe(t, "cell-0", s, 3)
	if err := f.unavailableFor(env, s, 3, ports.DeliveryObservationReleaseMissing); err != nil {
		t.Fatal(err)
	}
	f.elapse(t, "cell-0", observationTimeout-1*time.Second)
	if err := f.unavailableFor(env, s, 1, ports.DeliveryObservationReadFailed); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("unavailable report of report 1 after report 2 counted: %v, want ErrDeliveryStatusStale", err)
	}
	f.elapse(t, "cell-0", 2*time.Second)
	if p := f.progress(t, other); p.Decidable {
		t.Fatalf("progress of the other environment past the timeout = %+v, want undecidable", p)
	}
	if outcome, err := f.agent.ObserveCell(context.Background(), ports.CellReport{CellID: "cell-0", SessionID: s, ReportSeq: 4}); err != nil || outcome != ports.CellReportOpened {
		t.Fatalf("report 4 past the timeout: %s, %v; want opened", outcome, err)
	}
	// The new session gives no credit for the silence: the other environment keeps the 5
	// seconds it consumed between reports 1 and 2.
	f.carry(t, other, "uid-2", s, 4)
	f.wantConsumed(t, other, 5*time.Second, 4)
	var seq int64
	var reason string
	if err := f.admin.QueryRow(context.Background(), `SELECT unobservable_seq, unobservable_reason FROM delivery_cell_states WHERE environment_uid = $1`, env.UID).Scan(&seq, &reason); err != nil || seq != 3 || reason != string(ports.DeliveryObservationReleaseMissing) {
		t.Fatalf("the environment's unavailable report = %d %s, %v; want report 3's", seq, reason, err)
	}
}

// The reason of the latest unavailable report stays when one of an earlier report
// arrives late.
func TestTheLatestUnavailableReportKeepsItsReason(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-dark-reason", "cell-0", "uid-1")
	s := uuid.NewString()
	for seq := int64(1); seq <= 3; seq++ {
		f.observe(t, "cell-0", s, seq)
	}
	if err := f.unavailableFor(env, s, 3, ports.DeliveryObservationReleaseMissing); err != nil {
		t.Fatal(err)
	}
	if err := f.unavailableFor(env, s, 2, ports.DeliveryObservationReadFailed); err != nil {
		t.Fatal(err)
	}
	var seq int64
	var reason string
	if err := f.admin.QueryRow(context.Background(), `SELECT unobservable_seq, unobservable_reason FROM delivery_cell_states WHERE environment_uid = $1`, env.UID).Scan(&seq, &reason); err != nil || seq != 3 || reason != string(ports.DeliveryObservationReleaseMissing) {
		t.Fatalf("the environment's unavailable report = %d %s, %v; want report 3's", seq, reason, err)
	}
}

// A session that silence ended is over even under the same session ID: an unavailable
// report of it is stale in the next session.
func TestAnUnavailableReportOfASessionSilenceEndedIsStale(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-dark-silence", "cell-0", "uid-1")
	other := f.acked(t, "obs-dark-silence-other", "cell-0", "uid-2")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.elapse(t, "cell-0", observationTimeout+10*time.Second)
	if outcome, err := f.agent.ObserveCell(context.Background(), ports.CellReport{CellID: "cell-0", SessionID: s, ReportSeq: 2}); err != nil || outcome != ports.CellReportOpened {
		t.Fatalf("report 2 past the timeout: %s, %v; want opened", outcome, err)
	}
	f.carry(t, other, "uid-2", s, 2)
	if err := f.unavailableFor(env, s, 1, ports.DeliveryObservationReadFailed); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("unavailable report of the ended session's report 1: %v, want ErrDeliveryStatusStale", err)
	}
}

// Only a message of the session's latest report keeps the cell observed: an unavailable
// report of an earlier one, taken for its environment, does not.
func TestOnlyTheLatestReportKeepsTheCellObserved(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-dark-earlier", "cell-0", "uid-1")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.observe(t, "cell-0", s, 2)
	f.elapse(t, "cell-0", observationTimeout-5*time.Second)
	if err := f.unavailableFor(env, s, 1, ports.DeliveryObservationReadFailed); err != nil {
		t.Fatalf("unavailable report of report 1, not counted: %v, want taken", err)
	}
	f.elapse(t, "cell-0", 10*time.Second)
	if o, err := f.reader.CellObservation(context.Background(), "cell-0"); err != nil || o.State != ports.CellObservationUnknown {
		t.Fatalf("observation of cell-0 = %+v, %v; want unknown: report 2's last message is past the timeout", o, err)
	}
}

// An unavailable report of the report last counted for the environment is stale.
func TestAnUnavailableReportOfTheCountedReportIsStale(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-dark-counted", "cell-0", "uid-1")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.carry(t, env, "uid-1", s, 1)
	if err := f.unavailableFor(env, s, 1, ports.DeliveryObservationReadFailed); !errors.Is(err, ports.ErrDeliveryStatusStale) {
		t.Fatalf("unavailable report of the counted report 1: %v, want ErrDeliveryStatusStale", err)
	}
	if p := f.progress(t, env); !p.Decidable {
		t.Fatalf("progress = %+v, want decidable", p)
	}
}

// An unavailable report holds the environment back only in its own session: the next
// session's full status counts, from the report a new session ID opens at.
func TestAnUnavailableReportHoldsBackOnlyItsSession(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-dark-session", "cell-0", "uid-1")
	// The first session ID's second session opens at report 2, after a silence.
	first := uuid.NewString()
	f.observe(t, "cell-0", first, 1)
	f.elapse(t, "cell-0", observationTimeout+time.Second)
	f.observe(t, "cell-0", first, 2)
	f.unavailable(t, env, first, 2)
	next := uuid.NewString()
	f.observe(t, "cell-0", next, 1)
	f.carry(t, env, "uid-1", next, 1)
	if p := f.progress(t, env); !p.Decidable || p.LastCountedReportSeq != 1 {
		t.Fatalf("progress = %+v: the next session's full status did not count", p)
	}
}

// The instants of the cell's reports never go back: a report opened while the clock is
// behind the cell's latest message is taken at that message, so the time the clock
// stepped back is not counted when it catches up.
func TestAReportWhileTheClockIsBehindTakesTheLatestMessagesInstant(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-clock-behind", "cell-0", "uid-1")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	f.elapse(t, "cell-0", 5*time.Second)
	f.carry(t, env, "uid-1", s, 1)
	// The clock steps back 10 seconds: the recorded instants are 10 seconds ahead.
	f.elapse(t, "cell-0", -10*time.Second)
	f.observe(t, "cell-0", s, 2)
	f.unavailable(t, env, s, 2)
	f.observe(t, "cell-0", s, 3)
	f.carry(t, env, "uid-1", s, 3)
	// The clock is back where it was.
	f.elapse(t, "cell-0", 10*time.Second)
	f.observe(t, "cell-0", s, 4)
	f.carry(t, env, "uid-1", s, 4)
	f.wantConsumed(t, env, 0, 4)
}

// The observation timeout is above 0 and at most a day.
func TestTheObservationTimeoutIsAtMostADay(t *testing.T) {
	f := newObservationFixture(t)
	ctx := context.Background()
	if _, err := f.outboxWithTimeout(24*time.Hour+time.Second).ObserveCell(ctx, ports.CellReport{CellID: "cell-0", SessionID: uuid.NewString(), ReportSeq: 1}); !isDeliverySQLState(err, "LD006") {
		t.Fatalf("a report of a timeout above a day: %v, want LD006", err)
	}
	if outcome, err := f.outboxWithTimeout(24*time.Hour).ObserveCell(ctx, ports.CellReport{CellID: "cell-0", SessionID: uuid.NewString(), ReportSeq: 1}); err != nil || outcome != ports.CellReportOpened {
		t.Fatalf("a report of a day's timeout: %s, %v; want opened", outcome, err)
	}
}

// A status holds up to 64 components.
func TestAStatusHoldsSixtyFourComponents(t *testing.T) {
	f := newObservationFixture(t)
	env := f.acked(t, "obs-components-64", "cell-0", "uid-1")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	st := f.status(t, env, "uid-1", f.version(t, env), 1, false)
	st.SessionID, st.ReportSeq = s, 1
	for i := range 64 {
		st.Components = append(st.Components, ports.DeliveryComponent{Name: fmt.Sprintf("c%d", i), Role: "r", Epoch: 1, Revision: 1, Generation: 1, State: "Ready", Reason: "A"})
	}
	if _, err := f.agent.ReportStatus(context.Background(), st); err != nil {
		t.Fatalf("status of 64 components: %v", err)
	}
	if got := f.cellState(t, env); got.Status == nil || len(got.Status.Components) != 64 {
		t.Fatalf("cell state = %+v, want the status with its 64 components", got)
	}
}
