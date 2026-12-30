// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/leader"
)

// scriptedAcquirer answers Acquire and Heartbeat from queues and records
// Release, so the election can be driven step by step.
type scriptedAcquirer struct {
	mu         sync.Mutex
	acquires   []error // nil = lease granted
	heartbeats []error
	acquired   int
	released   []*leader.Lease
}

func (a *scriptedAcquirer) Acquire(context.Context, string, string, string) (*leader.Lease, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	err := leader.ErrNotLeader
	if len(a.acquires) > 0 {
		err, a.acquires = a.acquires[0], a.acquires[1:]
	}
	if err != nil {
		return nil, err
	}
	a.acquired++
	return &leader.Lease{Name: "loop-runtime-controller", GenerationID: int64(a.acquired)}, nil
}

func (a *scriptedAcquirer) Heartbeat(context.Context, *leader.Lease) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.heartbeats) == 0 {
		return nil
	}
	err := a.heartbeats[0]
	a.heartbeats = a.heartbeats[1:]
	return err
}

func (a *scriptedAcquirer) Release(_ context.Context, l *leader.Lease) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.released = append(a.released, l)
	return nil
}

// A fenced lease stops the loops it started — their context is cancelled —
// and the process re-enters the election, starting the loops again only once
// it holds a lease again.
func TestLoopsElection_AFenceStopsTheLoopsAndReentersTheElection(t *testing.T) {
	acq := &scriptedAcquirer{
		acquires:   []error{leader.ErrNotLeader, nil, nil},
		heartbeats: []error{nil, leader.ErrFenced},
	}
	tick := make(chan time.Time)
	e := &loopsElection{acquirer: acq, name: "loop-runtime-controller", cellID: "cell-0", holder: "pod-a", tick: tick, logger: discardLogger,
		renewDeadline: leader.DefaultConfig().RenewDeadline(), clock: leader.SystemClock{}}

	started := make(chan context.Context, 2)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.run(ctx, func(c context.Context) { started <- c }); close(done) }()

	tick <- time.Time{} // retry after ErrNotLeader -> lease 1
	first := <-started
	tick <- time.Time{} // heartbeat ok
	tick <- time.Time{} // heartbeat fenced -> loops stop, lease 2 acquired
	<-first.Done()
	second := <-started
	if second.Err() != nil {
		t.Fatal("the loops restarted with an already-cancelled context")
	}

	cancel()
	<-done
	<-second.Done()
	if len(acq.released) != 1 || acq.released[0].GenerationID != 2 {
		t.Fatalf("released %v, want exactly the held lease (generation 2) on shutdown", acq.released)
	}
}

// Without the lease the loops never start.
func TestLoopsElection_NoLeaseNoLoops(t *testing.T) {
	acq := &scriptedAcquirer{} // always ErrNotLeader
	tick := make(chan time.Time)
	e := &loopsElection{acquirer: acq, name: "loop-runtime-controller", cellID: "cell-0", holder: "pod-b", tick: tick, logger: discardLogger,
		renewDeadline: leader.DefaultConfig().RenewDeadline(), clock: leader.SystemClock{}}

	startedLoops := false
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.run(ctx, func(context.Context) { startedLoops = true }); close(done) }()
	tick <- time.Time{}
	tick <- time.Time{}
	cancel()
	<-done
	if startedLoops {
		t.Fatal("loops started without holding the lease")
	}
	if len(acq.released) != 0 {
		t.Fatal("released a lease it never held")
	}
}

// fakeClock is the election's clock in a test: Now is set by hand, and the
// timer of the renewal deadline fires only when the test fires it.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []chan time.Time
	asked  []time.Duration
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.timers = append(c.timers, ch)
	c.asked = append(c.asked, d)
	return ch
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// waitTimers waits until the election asked for n timers.
func (c *fakeClock) waitTimers(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.mu.Lock()
		got := len(c.timers)
		c.mu.Unlock()
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the election asked for %d renewal deadline timers, want %d", got, n)
		}
		time.Sleep(time.Millisecond)
	}
}

// fire fires the timer the election asked for last.
func (c *fakeClock) fire(t *testing.T) time.Duration {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.timers) == 0 {
		t.Fatal("the election asked for no renewal deadline timer")
	}
	c.timers[len(c.timers)-1] <- c.now
	return c.asked[len(c.asked)-1]
}

// failingAcquirer grants the lease, and every heartbeat fails with err; with
// hang set, a heartbeat blocks until its context ends.
type failingAcquirer struct {
	scriptedAcquirer
	err       error
	hang      bool
	deadlines chan time.Time
}

func (a *failingAcquirer) Heartbeat(ctx context.Context, _ *leader.Lease) error {
	if !a.hang {
		return a.err
	}
	d, ok := ctx.Deadline()
	if !ok {
		a.deadlines <- time.Time{}
		<-ctx.Done() // a heartbeat with no deadline stays here as long as the process
		return ctx.Err()
	}
	a.deadlines <- d
	<-ctx.Done()
	return ctx.Err()
}

// A leader whose heartbeats keep failing with an error that is not a fence
// stops its loops once its renewal deadline passes, before another replica
// may take the lease over (StaleAfter), and re-enters the election (#831).
func TestLoopsElection_HeartbeatsFailingPastTheRenewDeadlineStopTheLoops(t *testing.T) {
	acq := &failingAcquirer{scriptedAcquirer: scriptedAcquirer{acquires: []error{nil}}, err: errors.New("pool exhausted")}
	tick := make(chan time.Time)
	clock := &fakeClock{now: time.Unix(1000, 0)}
	cfg := leader.DefaultConfig()
	e := &loopsElection{acquirer: acq, name: "loop-runtime-controller", cellID: "cell-0", holder: "pod-a", tick: tick, logger: discardLogger,
		renewDeadline: cfg.RenewDeadline(), clock: clock}
	if cfg.RenewDeadline() >= cfg.StaleAfter {
		t.Fatalf("renew deadline %s is not before StaleAfter %s", cfg.RenewDeadline(), cfg.StaleAfter)
	}

	started := make(chan context.Context, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { e.run(ctx, func(c context.Context) { started <- c }); close(done) }()
	first := <-started

	for i := 0; i < 3; i++ {
		clock.advance(cfg.HeartbeatInterval)
		tick <- time.Time{} // the heartbeat fails, and is not a fence
	}
	if first.Err() != nil {
		t.Fatal("the loops stopped before the renewal deadline")
	}
	// The election asked for a timer when it held the lease, and again after each
	// failed heartbeat; the last one runs to the renewal deadline.
	clock.waitTimers(t, 4)
	clock.advance(cfg.RenewDeadline() - 3*cfg.HeartbeatInterval)
	if asked := clock.fire(t); asked > cfg.RenewDeadline() {
		t.Fatalf("the election's renewal timer was for %s, past the renew deadline %s", asked, cfg.RenewDeadline())
	}
	select {
	case <-first.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the loops kept running past the renewal deadline while every heartbeat failed")
	}
	cancel()
	<-done
	// The expired lease is left to go stale: released now, a successor could
	// take it while a statement the loops sent is still in flight.
	if len(acq.released) != 0 {
		t.Fatalf("released %v after the lease expired, want it left to go stale", acq.released)
	}
}

// A heartbeat stuck on a dead connection is bounded by the renewal deadline:
// the election gives it a context that ends when the deadline does, so the
// loops stop even though the call never answers (#831).
func TestLoopsElection_AHungHeartbeatEndsAtTheRenewDeadline(t *testing.T) {
	acq := &failingAcquirer{scriptedAcquirer: scriptedAcquirer{acquires: []error{nil}}, hang: true, deadlines: make(chan time.Time, 1)}
	tick := make(chan time.Time)
	cfg := leader.Config{StaleAfter: 3 * time.Second, HeartbeatInterval: 100 * time.Millisecond}
	e := &loopsElection{acquirer: acq, name: "loop-runtime-controller", cellID: "cell-0", holder: "pod-a", tick: tick, logger: discardLogger,
		renewDeadline: cfg.RenewDeadline(), clock: leader.SystemClock{}}

	started := make(chan context.Context, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { e.run(ctx, func(c context.Context) { started <- c }); close(done) }()
	first := <-started
	tick <- time.Time{}
	d := <-acq.deadlines
	if d.IsZero() {
		t.Fatal("the heartbeat has no deadline: a call stuck on a dead connection holds the loops as long as the process")
	}
	if latest := time.Now().Add(cfg.RenewDeadline()); d.After(latest) {
		t.Fatalf("the heartbeat's deadline %s is past the renew deadline %s from now (%s)", d, cfg.RenewDeadline(), latest)
	}
	select {
	case <-first.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the loops kept running after the hung heartbeat's deadline")
	}
	cancel()
	<-done
}

// Heartbeats that succeed keep the loops running past the renewal deadline:
// each success moves it.
func TestLoopsElection_SuccessfulHeartbeatsMoveTheRenewDeadline(t *testing.T) {
	acq := &scriptedAcquirer{acquires: []error{nil}}
	tick := make(chan time.Time)
	clock := &fakeClock{now: time.Unix(1000, 0)}
	cfg := leader.DefaultConfig()
	e := &loopsElection{acquirer: acq, name: "loop-runtime-controller", cellID: "cell-0", holder: "pod-a", tick: tick, logger: discardLogger,
		renewDeadline: cfg.RenewDeadline(), clock: clock}

	started := make(chan context.Context, 2)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.run(ctx, func(c context.Context) { started <- c }); close(done) }()
	first := <-started
	for i := 0; i < 10; i++ {
		clock.advance(cfg.HeartbeatInterval)
		tick <- time.Time{}
	}
	// 50 s of successful heartbeats: the timer the election asks for now runs
	// from the last one.
	tick <- time.Time{}
	clock.mu.Lock()
	asked := append([]time.Duration(nil), clock.asked...)
	clock.mu.Unlock()
	if len(asked) == 0 {
		t.Fatal("the election asked for no renewal deadline timer")
	}
	last := asked[len(asked)-1]
	if last != cfg.RenewDeadline() {
		t.Fatalf("after a successful heartbeat the renewal timer is for %s, want the full %s", last, cfg.RenewDeadline())
	}
	if first.Err() != nil {
		t.Fatal("the loops stopped while every heartbeat succeeded")
	}
	cancel()
	<-done
}

// An election with no renewal deadline or no clock would stop its loops at
// once or never: it refuses to run them.
func TestLoopsElection_WithoutARenewDeadlineRunsNoLoops(t *testing.T) {
	for name, e := range map[string]*loopsElection{
		"no renew deadline": {clock: leader.SystemClock{}},
		"no clock":          {renewDeadline: time.Second},
	} {
		e.acquirer, e.logger, e.tick = &scriptedAcquirer{acquires: []error{nil}}, discardLogger, make(chan time.Time)
		started := false
		e.run(context.Background(), func(context.Context) { started = true })
		if started {
			t.Errorf("%s: the loops started", name)
		}
	}
}

// slowAcquirer grants the lease, and each heartbeat succeeds after the clock
// moved by took: the database stamped it somewhere inside the call.
type slowAcquirer struct {
	scriptedAcquirer
	clock *fakeClock
	took  time.Duration
}

func (a *slowAcquirer) Heartbeat(context.Context, *leader.Lease) error {
	a.clock.advance(a.took)
	return nil
}

// The renewal deadline runs from the send of the last successful heartbeat,
// not from its answer: the database may have stamped it at the send, and
// another process may take the lease over StaleAfter after that stamp (#831).
func TestLoopsElection_TheRenewDeadlineRunsFromTheHeartbeatsSend(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1000, 0)}
	cfg := leader.DefaultConfig()
	acq := &slowAcquirer{scriptedAcquirer: scriptedAcquirer{acquires: []error{nil}}, clock: clock, took: 8 * time.Second}
	tick := make(chan time.Time)
	e := &loopsElection{acquirer: acq, name: "loop-runtime-controller", cellID: "cell-0", holder: "pod-a", tick: tick, logger: discardLogger,
		renewDeadline: cfg.RenewDeadline(), clock: clock}

	started := make(chan context.Context, 2)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.run(ctx, func(c context.Context) { started <- c }); close(done) }()
	<-started
	tick <- time.Time{} // a heartbeat that takes 8 s to answer
	clock.waitTimers(t, 2)
	clock.mu.Lock()
	asked := clock.asked[1]
	clock.mu.Unlock()
	if want := cfg.RenewDeadline() - acq.took; asked != want {
		t.Fatalf("after a heartbeat that answered in %s the renewal timer is for %s, want %s: the deadline runs from the send", acq.took, asked, want)
	}
	cancel()
	<-done
}

// slowAcquireAcquirer grants the lease only after the clock moved by took.
type slowAcquireAcquirer struct {
	scriptedAcquirer
	clock *fakeClock
	took  time.Duration
	once  sync.Once
}

func (a *slowAcquireAcquirer) Acquire(ctx context.Context, name, cellID, holder string) (*leader.Lease, error) {
	slow := false
	a.once.Do(func() { slow = true })
	if slow {
		a.clock.advance(a.took)
	}
	return a.scriptedAcquirer.Acquire(ctx, name, cellID, holder)
}

// A lease whose Acquire answered after the renewal deadline may already be
// stale in the database: the loops do not start under it, and the election
// starts again (#831).
func TestLoopsElection_ALeaseAcquiredPastTheRenewDeadlineStartsNoLoops(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1000, 0)}
	cfg := leader.DefaultConfig()
	acq := &slowAcquireAcquirer{scriptedAcquirer: scriptedAcquirer{acquires: []error{nil}}, clock: clock, took: cfg.RenewDeadline()}
	tick := make(chan time.Time)
	e := &loopsElection{acquirer: acq, name: "loop-runtime-controller", cellID: "cell-0", holder: "pod-a", tick: tick, logger: discardLogger,
		renewDeadline: cfg.RenewDeadline(), clock: clock}

	started := make(chan context.Context, 2)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.run(ctx, func(c context.Context) { started <- c }); close(done) }()
	tick <- time.Time{} // the election went past the late lease and asks again
	select {
	case <-started:
		t.Fatal("the loops started under a lease whose Acquire answered after the renewal deadline")
	default:
	}
	cancel()
	<-done
	if acq.acquired != 1 {
		t.Fatalf("acquired %d leases, want the one late lease", acq.acquired)
	}
}

// A heartbeat that gets stuck late in the window gets only what is left of
// the renewal deadline, not a whole one: its context ends with the deadline
// of the last success, so the loops stop on time (#831).
func TestLoopsElection_AHeartbeatStuckLateGetsOnlyWhatIsLeftOfTheDeadline(t *testing.T) {
	acq := &failingAcquirer{scriptedAcquirer: scriptedAcquirer{acquires: []error{nil}}, hang: true, deadlines: make(chan time.Time, 1)}
	tick := make(chan time.Time)
	clock := &fakeClock{now: time.Unix(1000, 0)}
	cfg := leader.DefaultConfig()
	e := &loopsElection{acquirer: acq, name: "loop-runtime-controller", cellID: "cell-0", holder: "pod-a", tick: tick, logger: discardLogger,
		renewDeadline: cfg.RenewDeadline(), clock: clock}

	started := make(chan context.Context, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { e.run(ctx, func(c context.Context) { started <- c }); close(done) }()
	first := <-started
	const left = 300 * time.Millisecond
	clock.advance(cfg.RenewDeadline() - left) // the lease was renewed when it was acquired, no heartbeat since
	sent := time.Now()
	tick <- time.Time{}
	d := <-acq.deadlines
	if d.IsZero() {
		t.Fatal("the heartbeat has no deadline")
	}
	if got := d.Sub(sent); got > left+time.Second {
		t.Fatalf("a heartbeat sent with %s of the renewal deadline left may run %s: past the deadline", left, got)
	}
	// The stuck call ended with its context; the time it took is the rest of
	// the deadline, and the timer the election asks for next runs out with it.
	clock.waitTimers(t, 2)
	clock.advance(left)
	clock.fire(t)
	select {
	case <-first.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the loops kept running after the stuck heartbeat's deadline")
	}
	cancel()
	<-done
}

// deadlineAcquirer grants the lease and records the deadline of the
// Acquire's context.
type deadlineAcquirer struct {
	scriptedAcquirer
	deadline time.Time
	sent     time.Time
}

func (a *deadlineAcquirer) Acquire(ctx context.Context, name, cellID, holder string) (*leader.Lease, error) {
	a.sent = time.Now()
	a.deadline, _ = ctx.Deadline()
	return a.scriptedAcquirer.Acquire(ctx, name, cellID, holder)
}

// The election production runs renews within the renewal deadline, before
// StaleAfter, and an Acquire waits no longer than that deadline: its answer
// after it would not be used (#831).
func TestNewLoopsElection_RenewsWithinTheRenewDeadline(t *testing.T) {
	cfg := leader.DefaultConfig()
	acq := &deadlineAcquirer{scriptedAcquirer: scriptedAcquirer{acquires: []error{nil}}}
	e := newLoopsElection(acq, cfg, "pod-a", make(chan time.Time), discardLogger)
	if e.renewDeadline != cfg.RenewDeadline() || e.renewDeadline >= cfg.StaleAfter {
		t.Fatalf("the election renews within %s, want the renew deadline %s, before StaleAfter %s", e.renewDeadline, cfg.RenewDeadline(), cfg.StaleAfter)
	}
	if _, ok := e.clock.(leader.SystemClock); !ok {
		t.Fatalf("the election reads %T, want the process's clock", e.clock)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	started := make(chan struct{}, 1)
	go func() { e.run(ctx, func(context.Context) { started <- struct{}{} }); close(done) }()
	<-started
	cancel()
	<-done
	if acq.deadline.IsZero() {
		t.Fatal("the Acquire has no deadline: one stuck on a dead connection holds the election")
	}
	if got := acq.deadline.Sub(acq.sent); got > cfg.RenewDeadline() {
		t.Fatalf("the Acquire may wait %s, past the renew deadline %s", got, cfg.RenewDeadline())
	}
}

// A heartbeat stuck on a dead connection ends when the process shuts down,
// not only at the renewal deadline.
func TestLoopsElection_AStuckHeartbeatEndsWithTheProcess(t *testing.T) {
	acq := &failingAcquirer{scriptedAcquirer: scriptedAcquirer{acquires: []error{nil}}, hang: true, deadlines: make(chan time.Time, 1)}
	tick := make(chan time.Time)
	e := &loopsElection{acquirer: acq, name: "loop-runtime-controller", cellID: "cell-0", holder: "pod-a", tick: tick, logger: discardLogger,
		renewDeadline: time.Hour, clock: leader.SystemClock{}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	started := make(chan struct{}, 1)
	go func() { e.run(ctx, func(context.Context) { started <- struct{}{} }); close(done) }()
	<-started
	tick <- time.Time{}
	<-acq.deadlines
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a stuck heartbeat held the election after the process context ended")
	}
}

// stuckAcquireAcquirer blocks every Acquire until its context ends.
type stuckAcquireAcquirer struct {
	scriptedAcquirer
	entered chan struct{}
}

func (a *stuckAcquireAcquirer) Acquire(ctx context.Context, _, _, _ string) (*leader.Lease, error) {
	select {
	case a.entered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

// An Acquire stuck on a dead connection ends when the process shuts down.
func TestLoopsElection_AStuckAcquireEndsWithTheProcess(t *testing.T) {
	acq := &stuckAcquireAcquirer{entered: make(chan struct{}, 1)}
	e := &loopsElection{acquirer: acq, name: "loop-runtime-controller", cellID: "cell-0", holder: "pod-a", tick: make(chan time.Time), logger: discardLogger,
		renewDeadline: time.Hour, clock: leader.SystemClock{}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.run(ctx, func(context.Context) {}); close(done) }()
	<-acq.entered
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a stuck Acquire held the election after the process context ended")
	}
}
