// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"log/slog"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/leader"
	"github.com/getloopscale/loop-runtime/pkg/domain"
)

// ---------------------------------------------------------------------------
// silenceKlog
// ---------------------------------------------------------------------------

func TestSilenceKlog_DoesNotPanic(t *testing.T) {
	// silenceKlog should be safe to call multiple times without panicking.
	silenceKlog()
	silenceKlog()
}

// ---------------------------------------------------------------------------
// cellID — additional edge cases
// ---------------------------------------------------------------------------

func TestCellID_EmptyEnvVar_ReturnsCellDefault(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_CELL_ID", "")
	got := cellID(config.Config{})
	if got != domain.DefaultCellID {
		t.Errorf("cellID() = %q, want %q for empty env var", got, domain.DefaultCellID)
	}
}

func TestCellID_WhitespaceEnvVar_ReturnsWhitespace(t *testing.T) {
	// The function returns the raw value, no trimming — verify contract
	t.Setenv("LOOP_RUNTIME_CELL_ID", " cell-with-spaces ")
	got := cellID(config.Config{})
	if got != " cell-with-spaces " {
		t.Errorf("cellID() = %q, want raw env value with spaces", got)
	}
}

// ---------------------------------------------------------------------------
// podName — additional edge cases
// ---------------------------------------------------------------------------

func TestPodName_EmptyHostname_ReturnsFallback(t *testing.T) {
	t.Setenv("HOSTNAME", "")
	got := podName()
	if got != "loop-runtime-controller" {
		t.Errorf("podName() = %q, want loop-runtime-controller for empty HOSTNAME", got)
	}
}

// ---------------------------------------------------------------------------
// newHealthServer — additional coverage
// ---------------------------------------------------------------------------

func TestHealthz_ReturnsJSON(t *testing.T) {
	srv := newHealthServer(nil, nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	w := httptest.NewRecorder()
	srv.Handler.ServeHTTP(w, req)

	body, _ := io.ReadAll(w.Body)
	var result map[string]string
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("healthz should return valid JSON: %v", err)
	}
	if result["status"] != "ok" {
		t.Errorf("status = %q, want ok", result["status"])
	}
}

func TestReadyz_IncludesAllFields_WhenValid(t *testing.T) {
	fake := &fakeDBTX{
		row: fakeRow{
			scan: func(dest ...any) error {
				*dest[0].(*int64) = 42
				*dest[1].(*string) = "my-pod"
				return nil
			},
		},
	}
	acq := leader.NewAcquirer(fake, leader.DefaultConfig())
	lease := &leader.Lease{
		Name:         leaderLoopName,
		CellID:       "cell-sfo3",
		Holder:       "my-pod",
		GenerationID: 42,
	}

	srv := newHealthServer(nil, acq, lease)
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	w := httptest.NewRecorder()
	srv.Handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("/readyz = %d, want 200", w.Code)
	}

	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// Verify all expected fields are present
	expected := map[string]any{
		"status":     "ok",
		"generation": float64(42),
		"holder":     "my-pod",
		"name":       leaderLoopName,
		"cell_id":    "cell-sfo3",
	}
	for k, want := range expected {
		got, ok := body[k]
		if !ok {
			t.Errorf("missing field %q in readyz response", k)
			continue
		}
		if got != want {
			t.Errorf("readyz[%q] = %v, want %v", k, got, want)
		}
	}
}

func TestReadyz_Fenced_IncludesErrorField(t *testing.T) {
	fake := &fakeDBTX{
		row: fakeRow{
			scan: func(dest ...any) error {
				*dest[0].(*int64) = 999
				*dest[1].(*string) = "other-pod"
				return nil
			},
		},
	}
	acq := leader.NewAcquirer(fake, leader.DefaultConfig())
	lease := &leader.Lease{
		Name:         leaderLoopName,
		CellID:       domain.DefaultCellID,
		Holder:       "my-pod",
		GenerationID: 1,
	}

	srv := newHealthServer(nil, acq, lease)
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	w := httptest.NewRecorder()
	srv.Handler.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz = %d, want 503", w.Code)
	}

	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["error"] == nil || body["error"] == "" {
		t.Error("fenced readyz should include non-empty error field")
	}
}

func TestHealthServer_MetricsEndpoint_Returns200(t *testing.T) {
	srv := newHealthServer(nil, nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	srv.Handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("/metrics = %d, want 200", w.Code)
	}
}

func TestHealthServer_UnknownPath_Returns404(t *testing.T) {
	srv := newHealthServer(nil, nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/unknown", nil)
	w := httptest.NewRecorder()
	srv.Handler.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("/unknown = %d, want 404", w.Code)
	}
}

// ---------------------------------------------------------------------------
// leaderLoopName constant
// ---------------------------------------------------------------------------

func TestLeaderLoopName_IsLoopRuntimeController(t *testing.T) {
	if leaderLoopName != "loop-runtime-controller" {
		t.Errorf("leaderLoopName = %q, want loop-runtime-controller", leaderLoopName)
	}
}

// ---------------------------------------------------------------------------
// healthPort constant
// ---------------------------------------------------------------------------

func TestHealthPort_Is9091(t *testing.T) {
	if healthPort != ":9091" {
		t.Errorf("healthPort = %q, want :9091", healthPort)
	}
}

// ---------------------------------------------------------------------------
// runHeartbeat — cancel propagation
// ---------------------------------------------------------------------------

func TestRunHeartbeat_StopsOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup

	// Use a fakeDBTX that returns the same generation+holder so
	// heartbeat succeeds (no fencing).
	fake := &fakeDBTX{
		row: fakeRow{
			scan: func(dest ...any) error {
				*dest[0].(*int64) = 1
				*dest[1].(*string) = "test-pod"
				return nil
			},
		},
	}
	acq := leader.NewAcquirer(fake, leader.DefaultConfig())
	lease := &leader.Lease{
		Name:         leaderLoopName,
		CellID:       domain.DefaultCellID,
		Holder:       "test-pod",
		GenerationID: 1,
	}

	wg.Add(1)
	go runHeartbeat(ctx, &wg, acq, lease, productionTimers(), slog.Default(), func() {}, make(chan leader.HoldEnd, 1))

	// Cancel immediately — runHeartbeat should return quickly
	cancel()

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()

	select {
	case <-done:
		// passed
	case <-time.After(3 * time.Second):
		t.Fatal("runHeartbeat did not stop within 3s after context cancellation")
	}
}

func TestRunHeartbeat_InvokesCancelRoot_WhenFenced(t *testing.T) {
	// Simulate fencing: heartbeat sees a different generation → ErrFenced.
	// The heartbeat loop should call cancelRoot and return.
	fake := &fakeDBTX{
		row: fakeRow{
			scan: func(dest ...any) error {
				// Return a higher generation from a different holder
				*dest[0].(*int64) = 100
				*dest[1].(*string) = "other-pod"
				return nil
			},
		},
	}
	acq := leader.NewAcquirer(fake, leader.DefaultConfig())
	lease := &leader.Lease{
		Name:         leaderLoopName,
		CellID:       domain.DefaultCellID,
		Holder:       "my-pod",
		GenerationID: 1,
	}

	// Use a context that will NOT be cancelled externally, so only
	// cancelRoot from fencing stops the heartbeat.
	ctx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()

	cancelCalled := make(chan struct{}, 1)
	cancelFn := func() {
		cancelCalled <- struct{}{}
		rootCancel()
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go runHeartbeat(ctx, &wg, acq, lease, productionTimers(), slog.Default(), cancelFn, make(chan leader.HoldEnd, 1))

	select {
	case <-cancelCalled:
		// cancelRoot was invoked — heartbeat detected fencing
	case <-time.After(10 * time.Second):
		rootCancel() // clean up
		t.Fatal("heartbeat did not invoke cancelRoot within 10s after fencing")
	}

	// Wait for goroutine cleanup
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("runHeartbeat goroutine did not exit after fencing")
	}
}

// ---------------------------------------------------------------------------
// fakeDBTX — verify test helpers work
// ---------------------------------------------------------------------------

func TestFakeDBTX_Query_ReturnsNil(t *testing.T) {
	f := &fakeDBTX{}
	rows, err := f.Query(context.Background(), "SELECT 1")
	if rows != nil || err != nil {
		t.Errorf("Query should return nil, nil; got %v, %v", rows, err)
	}
}

func TestFakeDBTX_Exec_ReturnsZero(t *testing.T) {
	f := &fakeDBTX{}
	result, err := f.Exec(context.Background(), "UPDATE x SET y=1")
	if err != nil {
		t.Fatalf("Exec should return nil error; got %v", err)
	}
	_ = result // zero value is valid
}

func TestFakeRow_Scan_InvokesFn(t *testing.T) {
	called := false
	row := fakeRow{
		scan: func(dest ...any) error {
			called = true
			return nil
		},
	}
	_ = row.Scan()
	if !called {
		t.Error("scan function was not called")
	}
}

func TestStubConfig_ReturnsZeroValue(t *testing.T) {
	cfg := stubConfig()
	if cfg.BaseDomain != "" {
		t.Errorf("stubConfig().BaseDomain = %q, want empty", cfg.BaseDomain)
	}
}

// ---------------------------------------------------------------------------
// Env var isolation — verify t.Setenv cleanup works
// ---------------------------------------------------------------------------

func TestCellID_EnvIsolation(t *testing.T) {
	// First subtest sets the env var
	t.Run("set", func(t *testing.T) {
		t.Setenv("LOOP_RUNTIME_CELL_ID", "cell-isolated")
		if got := cellID(config.Config{}); got != "cell-isolated" {
			t.Errorf("got %q", got)
		}
	})

	// Second subtest should see the original value (unset by cleanup)
	t.Run("after_cleanup", func(t *testing.T) {
		// We cannot guarantee LOOP_RUNTIME_CELL_ID is unset in the outer scope,
		// but we can verify cellID returns SOMETHING without panicking
		got := cellID(config.Config{})
		if got == "" {
			t.Error("cellID should never return empty string")
		}
	})
}

func init() {
	// Ensure HOSTNAME is accessible during tests
	_ = os.Getenv("HOSTNAME")
}

// failingHeartbeater answers every heartbeat with err.
type failingHeartbeater struct{ err error }

func (h failingHeartbeater) Heartbeat(context.Context, *leader.Lease) error { return h.err }

// A controller whose heartbeats keep failing with an error that is not a
// fence stops its loops (cancelRoot) once the renewal deadline passes, before
// another controller or API replica may take the lease over (#831).
func TestRunHeartbeat_InvokesCancelRoot_WhenNoHeartbeatSucceedsWithinTheRenewDeadline(t *testing.T) {
	ctx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()
	cancelCalled := make(chan struct{}, 1)
	cancelFn := func() {
		cancelCalled <- struct{}{}
		rootCancel()
	}
	timers := leaseTimers{renewed: time.Now(), renewDeadline: 200 * time.Millisecond, interval: 10 * time.Millisecond, clock: leader.SystemClock{}}
	lease := &leader.Lease{Name: leaderLoopName, CellID: domain.DefaultCellID, Holder: "my-pod", GenerationID: 1}

	var wg sync.WaitGroup
	wg.Add(1)
	ended := make(chan leader.HoldEnd, 1)
	go runHeartbeat(ctx, &wg, failingHeartbeater{err: errors.New("statement timeout")}, lease, timers, slog.Default(), cancelFn, ended)

	select {
	case <-cancelCalled:
	case <-time.After(10 * time.Second):
		t.Fatal("the controller kept its loops running while every heartbeat failed past the renewal deadline")
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("runHeartbeat did not return after the renewal deadline")
	}
	if end := <-ended; end != leader.HoldExpired || releaseAtShutdown(end) {
		t.Fatalf("the heartbeat ended %s and the lease is released at shutdown: %v; want expired and left to go stale", end, releaseAtShutdown(end))
	}
}

// productionTimers are the timers acquireLeaderLease gives a lease just taken.
func productionTimers() leaseTimers {
	cfg := leader.DefaultConfig()
	return leaseTimers{renewed: time.Now(), renewDeadline: cfg.RenewDeadline(), interval: cfg.HeartbeatInterval, clock: leader.SystemClock{}}
}

// testClock is a clock set by hand.
type testClock struct{ now time.Time }

func (c *testClock) Now() time.Time                         { return c.now }
func (c *testClock) After(d time.Duration) <-chan time.Time { return make(chan time.Time) }

// takerFunc is a leaseTaker from a function.
type takerFunc func(ctx context.Context) (*leader.Lease, error)

func (f takerFunc) Acquire(ctx context.Context, _, _, _ string) (*leader.Lease, error) { return f(ctx) }

// The controller takes its lease within the renewal deadline: the Acquire
// waits no longer, the timers run from its send, and a lease answered at or
// after the deadline is refused, since it may be stale already (#831).
func TestAcquireLeaderLease_RunsTheRenewDeadlineFromTheSend(t *testing.T) {
	cfg := leader.DefaultConfig()
	sent := time.Unix(1000, 0)
	for _, c := range []struct {
		took    time.Duration
		refused bool
	}{{0, false}, {cfg.RenewDeadline() - time.Millisecond, false}, {cfg.RenewDeadline(), true}, {cfg.RenewDeadline() + time.Second, true}} {
		clock := &testClock{now: sent}
		var deadline time.Time
		var called time.Time
		lease, timers, err := acquireLeaderLease(context.Background(), takerFunc(func(ctx context.Context) (*leader.Lease, error) {
			called = time.Now()
			deadline, _ = ctx.Deadline()
			clock.now = clock.now.Add(c.took)
			return &leader.Lease{Name: leaderLoopName, GenerationID: 1}, nil
		}), domain.DefaultCellID, "my-pod", cfg, clock)
		if deadline.IsZero() || deadline.Sub(called) > cfg.RenewDeadline() {
			t.Fatalf("answered after %s: the Acquire may wait until %s (called %s), past the renew deadline %s", c.took, deadline, called, cfg.RenewDeadline())
		}
		if c.refused {
			if !errors.Is(err, errLeaseAnsweredLate) {
				t.Errorf("answered %s after its send: error %v, want the lease refused as late", c.took, err)
			}
			continue
		}
		if err != nil || lease == nil {
			t.Fatalf("answered %s after its send: %v", c.took, err)
		}
		if timers.renewed != sent || timers.renewDeadline != cfg.RenewDeadline() || timers.renewDeadline >= cfg.StaleAfter ||
			timers.interval != cfg.HeartbeatInterval || timers.clock != leader.Clock(clock) {
			t.Errorf("answered %s after its send: timers %+v, want renewed at the send %s within %s, before StaleAfter %s", c.took, timers, sent, cfg.RenewDeadline(), cfg.StaleAfter)
		}
	}
	notLeader := takerFunc(func(context.Context) (*leader.Lease, error) { return nil, leader.ErrNotLeader })
	if _, _, err := acquireLeaderLease(context.Background(), notLeader, domain.DefaultCellID, "my-pod", cfg, &testClock{now: sent}); !errors.Is(err, leader.ErrNotLeader) {
		t.Errorf("a live peer's lease: error %v, want ErrNotLeader", err)
	}
}

// Only a lease that went unrenewed past its deadline is left to go stale at
// shutdown; the others are released so the next holder starts at once.
func TestReleaseAtShutdown(t *testing.T) {
	for end, want := range map[leader.HoldEnd]bool{leader.HoldDone: true, leader.HoldFenced: true, leader.HoldExpired: false} {
		if got := releaseAtShutdown(end); got != want {
			t.Errorf("heartbeat ended %s: release %v, want %v", end, got, want)
		}
	}
}

// recordingReleaser records the leases it releases.
type recordingReleaser struct{ released []*leader.Lease }

func (r *recordingReleaser) Release(_ context.Context, l *leader.Lease) error {
	r.released = append(r.released, l)
	return nil
}

// At shutdown the controller releases its lease, unless its heartbeat ended
// with the lease unrenewed past its deadline: that one is left to go stale
// (#831).
func TestReleaseLeaseAtShutdown_LeavesAnExpiredLeaseToGoStale(t *testing.T) {
	lease := &leader.Lease{Name: leaderLoopName, GenerationID: 1}
	for name, c := range map[string]struct {
		end      *leader.HoldEnd
		released bool
	}{
		"heartbeat still running": {nil, true},
		"shut down":               {ptr(leader.HoldDone), true},
		"fenced":                  {ptr(leader.HoldFenced), true},
		"expired":                 {ptr(leader.HoldExpired), false},
	} {
		ended := make(chan leader.HoldEnd, 1)
		if c.end != nil {
			ended <- *c.end
		}
		r := &recordingReleaser{}
		got := releaseLeaseAtShutdown(r, lease, ended, slog.Default())
		if got != c.released || (len(r.released) == 1) != c.released {
			t.Errorf("%s: released %v (%d calls), want %v", name, got, len(r.released), c.released)
		}
	}
}

// A heartbeat stuck on a dead connection ends when the controller shuts down,
// and an Acquire stuck at startup ends with SIGTERM too.
func TestRunHeartbeat_AStuckHeartbeatEndsWithTheProcess(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	timers := leaseTimers{renewed: time.Now(), renewDeadline: time.Hour, interval: 10 * time.Millisecond, clock: leader.SystemClock{}}
	entered := make(chan struct{}, 1)
	stuck := stuckHeartbeater{entered: entered}
	go runHeartbeat(ctx, &wg, stuck, &leader.Lease{Name: leaderLoopName}, timers, slog.Default(), func() {}, make(chan leader.HoldEnd, 1))
	<-entered
	cancel()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a stuck heartbeat held runHeartbeat after the process context ended")
	}

	actx, acancel := context.WithCancel(context.Background())
	errs := make(chan error, 1)
	go func() {
		_, _, err := acquireLeaderLease(actx, takerFunc(func(ctx context.Context) (*leader.Lease, error) {
			acancel()
			<-ctx.Done()
			return nil, ctx.Err()
		}), domain.DefaultCellID, "my-pod", leader.Config{StaleAfter: time.Hour, HeartbeatInterval: time.Minute}, leader.SystemClock{})
		errs <- err
	}()
	select {
	case err := <-errs:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a stuck Acquire ended with %v, want the process's cancellation", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a stuck Acquire held the controller's startup after the process context ended")
	}
}

// stuckHeartbeater blocks every heartbeat until its context ends.
type stuckHeartbeater struct{ entered chan<- struct{} }

func (h stuckHeartbeater) Heartbeat(ctx context.Context, _ *leader.Lease) error {
	select {
	case h.entered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return ctx.Err()
}

func ptr[T any](v T) *T { return &v }
