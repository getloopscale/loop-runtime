// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryprogress_test

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/loop-runtime/operators/internal/deliveryprogress"
)

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newTracker() (*deliveryprogress.Tracker, *clock) {
	c := &clock{now: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)}
	return deliveryprogress.New(5*time.Minute, c.Now), c
}

// A standby agent waits for the lease and claims nothing: it is ready, so a rollout or a
// probe does not take it for a broken one.
func TestAStandbyAgentIsReady(t *testing.T) {
	tr, c := newTracker()
	c.advance(time.Hour)
	if err := tr.Check(nil); err != nil {
		t.Fatalf("a standby agent is not ready: %v", err)
	}
}

// The leader has the stale bound from its start to hear from the gateway once, and the
// bound again after each answer. Past it the agent is not ready, and says for how long.
func TestTheLeaderIsReadyOnlyWhileTheGatewayAnswers(t *testing.T) {
	tr, c := newTracker()
	tr.Started()
	c.advance(5*time.Minute - time.Second)
	if err := tr.Check(nil); err != nil {
		t.Fatalf("not ready within the bound of its start: %v", err)
	}
	c.advance(2 * time.Second)
	err := tr.Check(nil)
	if err == nil {
		t.Fatal("ready after the bound with no answer from the gateway")
	}
	if !strings.Contains(err.Error(), "5m1s") || !strings.Contains(err.Error(), "5m0s") {
		t.Errorf("the refusal %q does not say how long the agent went without an answer, and the bound", err)
	}
	tr.Progressed()
	if err := tr.Check(nil); err != nil {
		t.Fatalf("not ready right after an answer: %v", err)
	}
	c.advance(5*time.Minute - time.Second)
	if err := tr.Check(nil); err != nil {
		t.Fatalf("not ready within the bound of the last answer: %v", err)
	}
	c.advance(2 * time.Second)
	if err := tr.Check(nil); err == nil {
		t.Fatal("ready after the bound of the last answer")
	}
}

// A round that failed is no answer: an agent whose every claim fails is not ready once the
// bound passes, however many rounds it runs.
func TestFailedRoundsAreNoProgress(t *testing.T) {
	tr, c := newTracker()
	tr.Started()
	for range 10 {
		c.advance(time.Minute)
		tr.RoundEnded(0, errors.New("claim: the cell gateway is unavailable"))
	}
	if err := tr.Check(nil); err == nil {
		t.Fatal("ready after ten minutes of failed rounds")
	}
}

// Each round is counted by what it did: delivered commands, found none, or failed.
func TestRoundsAreCountedByResult(t *testing.T) {
	tr, _ := newTracker()
	before := map[string]float64{}
	for _, r := range []string{"delivered", "idle", "failed"} {
		before[r] = testutil.ToFloat64(deliveryprogress.Rounds.WithLabelValues(r))
	}
	tr.RoundEnded(3, nil)
	tr.RoundEnded(0, nil)
	tr.RoundEnded(0, nil)
	tr.RoundEnded(2, errors.New("acknowledge: not served"))
	for r, want := range map[string]float64{"delivered": 1, "idle": 2, "failed": 1} {
		if got := testutil.ToFloat64(deliveryprogress.Rounds.WithLabelValues(r)) - before[r]; got != want {
			t.Errorf("rounds %s rose by %v, want %v", r, got, want)
		}
	}
}

// The time of the last answer is exported, so a dashboard shows the agent that stopped.
func TestTheLastAnswerIsExported(t *testing.T) {
	tr, c := newTracker()
	tr.Started()
	c.advance(time.Minute)
	tr.Progressed()
	if got, want := testutil.ToFloat64(deliveryprogress.LastProgress), float64(c.Now().Unix()); got != want {
		t.Fatalf("last progress = %v, want %v", got, want)
	}
}
