// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliverysignals_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/loop-runtime/api/internal/deliverysignals"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

var observed = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

const (
	pending  = "loop_runtime_delivery_pending_commands"
	overdue  = "loop_runtime_delivery_overdue_seconds"
	claimAge = "loop_runtime_delivery_last_claim_age_seconds"
	oldest   = "loop_runtime_delivery_oldest_pending_seconds"
)

// source answers each read with the next of its answers, and keeps answering the last one.
type source struct {
	mu      sync.Mutex
	answers []answer
	reads   int
}

type answer struct {
	signals []ports.DeliveryCellSignal
	err     error
}

func (s *source) CellSignals(context.Context) ([]ports.DeliveryCellSignal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.answers[min(s.reads, len(s.answers)-1)]
	s.reads++
	return a.signals, a.err
}

func (s *source) readCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads
}

func newCollector(t *testing.T, answers ...answer) *deliverysignals.Collector {
	t.Helper()
	return newCollectorAt(t, func() time.Time { return observed }, answers...)
}

func newCollectorAt(t *testing.T, now func() time.Time, answers ...answer) *deliverysignals.Collector {
	t.Helper()
	resetSeries()
	t.Cleanup(resetSeries)
	return deliverysignals.New(&source{answers: answers}, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Hour, now)
}

func resetSeries() {
	metrics.DeliveryOldestPendingSeconds.Reset()
	metrics.DeliveryPendingCommands.Reset()
	metrics.DeliveryOverdueSeconds.Reset()
	metrics.DeliveryLastClaimAgeSeconds.Reset()
}

// series returns the value of each cell's series of the metric, by cell, as the registry
// the API's /metrics serves gathers them.
func series(t *testing.T, name string) map[string]float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "cell" {
					out[l.GetValue()] = m.GetGauge().GetValue()
				}
			}
		}
	}
	return out
}

func equal(a, b map[string]float64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func expectSeries(t *testing.T, name string, want map[string]float64) {
	t.Helper()
	if got := series(t, name); !equal(got, want) {
		t.Errorf("%s = %v, want %v", name, got, want)
	}
}

// Each cell the gateway serves exports how many commands wait, how long the oldest due one
// has been due and how long ago its agent claimed, measured on the database's clock.
func TestServedCellsExportTheirDeliverySignals(t *testing.T) {
	c := newCollector(t, answer{signals: []ports.DeliveryCellSignal{
		{CellID: "cell-0", Status: "active", Pending: 3, OldestDueAt: observed.Add(-200 * time.Second),
			OldestPendingAt: observed.Add(-300 * time.Second), LastClaimAt: observed.Add(-4 * time.Second), ObservedAt: observed},
		{CellID: "cell-1", Status: "draining", Pending: 1, OldestPendingAt: observed.Add(-3 * time.Hour),
			LastClaimAt: observed.Add(-7 * time.Second), ObservedAt: observed},
		{CellID: "cell-2", Status: "maintenance", ObservedAt: observed},
	}})
	if err := c.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	expectSeries(t, pending, map[string]float64{"cell-0": 3, "cell-1": 1, "cell-2": 0})
	// cell-1's command is claimed or deferred: nothing of it is due.
	expectSeries(t, overdue, map[string]float64{"cell-0": 200, "cell-1": 0, "cell-2": 0})
	// cell-2's agent never claimed: it has no claim age, not an age of zero.
	expectSeries(t, claimAge, map[string]float64{"cell-0": 4, "cell-1": 7})
	// cell-1's command is not due, and still pending for 3 hours.
	expectSeries(t, oldest, map[string]float64{"cell-0": 300, "cell-1": 10800, "cell-2": 0})
}

// A retired cell, or a status the gateway does not serve, has no agent to wait for.
func TestCellsTheGatewayDoesNotServeExportNothing(t *testing.T) {
	c := newCollector(t, answer{signals: []ports.DeliveryCellSignal{
		{CellID: "cell-0", Status: "active", ObservedAt: observed},
		{CellID: "cell-9", Status: "retired", Pending: 2, OldestDueAt: observed.Add(-time.Hour),
			LastClaimAt: observed.Add(-time.Hour), ObservedAt: observed},
		{CellID: "cell-8", Status: "quarantined", Pending: 1, OldestDueAt: observed.Add(-time.Hour), ObservedAt: observed},
	}})
	if err := c.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	expectSeries(t, pending, map[string]float64{"cell-0": 0})
	expectSeries(t, overdue, map[string]float64{"cell-0": 0})
	expectSeries(t, claimAge, map[string]float64{})
	expectSeries(t, oldest, map[string]float64{"cell-0": 0})
}

// A cell retired or removed since the last read loses its series, and a cell whose claim
// time is gone loses its claim age: no value outlives what it measured.
func TestACellThatLeavesTheReadLosesItsSeries(t *testing.T) {
	c := newCollector(t,
		answer{signals: []ports.DeliveryCellSignal{
			{CellID: "cell-0", Status: "active", Pending: 1, OldestDueAt: observed.Add(-time.Minute),
				LastClaimAt: observed.Add(-time.Second), ObservedAt: observed},
			{CellID: "cell-1", Status: "active", Pending: 2, OldestDueAt: observed.Add(-time.Minute),
				LastClaimAt: observed.Add(-time.Second), ObservedAt: observed},
		}},
		answer{signals: []ports.DeliveryCellSignal{
			{CellID: "cell-0", Status: "active", ObservedAt: observed},
			{CellID: "cell-1", Status: "retired", ObservedAt: observed},
		}},
	)
	for range 2 {
		if err := c.Collect(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	expectSeries(t, pending, map[string]float64{"cell-0": 0})
	expectSeries(t, overdue, map[string]float64{"cell-0": 0})
	expectSeries(t, claimAge, map[string]float64{})
	expectSeries(t, oldest, map[string]float64{"cell-0": 0})
}

// A failed read keeps the last values while they are recent, so one failed read does not
// restart the alerts' 5 minutes, and removes them once they are older than KeepFor, so no
// value stands long for a cell nobody reads. Every failure is counted.
func TestAFailedReadKeepsTheLastValuesOnlyWhileRecent(t *testing.T) {
	var mu sync.Mutex
	now := observed
	at := func(d time.Duration) { mu.Lock(); now = observed.Add(d); mu.Unlock() }
	c := newCollectorAt(t, func() time.Time { mu.Lock(); defer mu.Unlock(); return now },
		answer{signals: []ports.DeliveryCellSignal{
			{CellID: "cell-0", Status: "active", Pending: 1, OldestDueAt: observed.Add(-time.Minute),
				LastClaimAt: observed.Add(-time.Second), ObservedAt: observed},
		}},
		answer{err: errors.New("connection refused")},
	)
	if err := c.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := testutil.ToFloat64(metrics.DeliverySignalReadFailures)
	at(deliverysignals.KeepFor)
	if err := c.Collect(context.Background()); err == nil {
		t.Fatal("the failed read returned no error")
	}
	expectSeries(t, pending, map[string]float64{"cell-0": 1})
	expectSeries(t, overdue, map[string]float64{"cell-0": 60})
	expectSeries(t, claimAge, map[string]float64{"cell-0": 1})

	at(deliverysignals.KeepFor + time.Second)
	if err := c.Collect(context.Background()); err == nil {
		t.Fatal("the failed read returned no error")
	}
	if got := testutil.ToFloat64(metrics.DeliverySignalReadFailures) - before; got != 2 {
		t.Errorf("read failures rose by %v, want 2", got)
	}
	expectSeries(t, pending, map[string]float64{})
	expectSeries(t, overdue, map[string]float64{})
	expectSeries(t, claimAge, map[string]float64{})
	expectSeries(t, oldest, map[string]float64{})
}

// A command whose due time is ahead of the database's clock is not overdue, whatever the
// skew between the read's columns.
func TestOverdueIsNeverNegative(t *testing.T) {
	c := newCollector(t, answer{signals: []ports.DeliveryCellSignal{
		{CellID: "cell-0", Status: "active", Pending: 1, OldestDueAt: observed.Add(time.Second),
			LastClaimAt: observed.Add(time.Second), ObservedAt: observed},
	}})
	if err := c.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	expectSeries(t, overdue, map[string]float64{"cell-0": 0})
	expectSeries(t, claimAge, map[string]float64{"cell-0": 0})
}

// The collector reads once when it starts, and its series go when it stops: the process
// that loses the lead stops its loops, and its last values must not keep an alert firing.
func TestStoppedCollectorLeavesNoSeries(t *testing.T) {
	resetSeries()
	t.Cleanup(resetSeries)
	src := &source{answers: []answer{{signals: []ports.DeliveryCellSignal{
		{CellID: "cell-0", Status: "active", Pending: 1, OldestDueAt: observed.Add(-time.Minute),
			LastClaimAt: observed.Add(-time.Second), ObservedAt: observed},
	}}}}
	c := deliverysignals.New(src, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Hour, time.Now)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Start(ctx); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for src.readCount() == 0 || len(series(t, pending)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the collector did not read when it started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	expectSeries(t, pending, map[string]float64{})
	expectSeries(t, overdue, map[string]float64{})
	expectSeries(t, claimAge, map[string]float64{})
	expectSeries(t, oldest, map[string]float64{})
}

// blockingSource answers only when the read's context ends, as a pool with no free
// connection does.
type blockingSource struct{}

func (blockingSource) CellSignals(ctx context.Context) ([]ports.DeliveryCellSignal, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// A read that hangs is bounded by the interval and counted as a failed read, so KeepFor
// and LoopRuntimeDeliverySignalsUnread still apply to it.
func TestAHangingReadFailsWithinTheInterval(t *testing.T) {
	resetSeries()
	t.Cleanup(resetSeries)
	c := deliverysignals.New(blockingSource{}, slog.New(slog.NewTextHandler(io.Discard, nil)), 50*time.Millisecond, time.Now)
	before := testutil.ToFloat64(metrics.DeliverySignalReadFailures)
	done := make(chan error, 1)
	go func() { done <- c.Collect(context.Background()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a read that hung returned no error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a read that hangs held the collector past its interval")
	}
	if got := testutil.ToFloat64(metrics.DeliverySignalReadFailures) - before; got != 1 {
		t.Errorf("read failures rose by %v, want 1", got)
	}
}
