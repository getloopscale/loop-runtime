// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package deliveryprogress tells whether a cell's delivery agent is getting answers from the
// API's cell gateway (#1395): a claim the gateway accepted, or a reply the outbox decided. A
// claim refused (a bad request, a certificate or a cell status the gateway rejects) is no
// answer, since the agent cannot deliver through it. The agent's readiness fails once the
// leader has gone the stale bound without one; a standby, which waits for the lease and asks nothing, stays
// ready. It is readiness, not liveness: a restart does not repair a gateway that does not
// answer, and the API side sees the same stall in loop_runtime_delivery_last_claim_age_seconds.
package deliveryprogress

import (
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// DefaultStale is how long the leader may go without an answer from the gateway and stay
// ready: more than three times the longest healthy wait between two answers, one reply
// sent three times (--reply-attempts) with a 30 second bound each (--request-timeout), and
// five times the longest pause after failed claims (--max-backoff, one minute).
const DefaultStale = 5 * time.Minute

var (
	// Rounds counts the agent's rounds by result: delivered (the claim took commands),
	// idle (it took none) and failed.
	Rounds = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "loop_runtime_delivery_agent_rounds_total",
		Help: "Rounds of the cell's delivery agent, by result: delivered, idle or failed.",
	}, []string{"result"})
	// LastProgress is when the gateway last answered the agent, in seconds since the epoch.
	LastProgress = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "loop_runtime_delivery_agent_last_progress_timestamp_seconds",
		Help: "When the cell gateway last answered the cell's delivery agent, in seconds since the epoch.",
	})
)

func init() {
	ctrlmetrics.Registry.MustRegister(Rounds, LastProgress)
	// Every result has a series from the start, so a rate of failed rounds is defined
	// before the first one.
	for _, r := range []string{"delivered", "idle", "failed"} {
		Rounds.WithLabelValues(r)
	}
}

// Tracker hears of the agent's work and answers its readiness.
type Tracker struct {
	stale time.Duration
	now   func() time.Time

	mu      sync.Mutex
	started bool
	last    time.Time
}

// New returns a tracker that refuses readiness after stale without an answer; now is its
// clock.
func New(stale time.Duration, now func() time.Time) *Tracker {
	return &Tracker{stale: stale, now: now}
}

// Started is called when the agent takes the lease and starts claiming: the bound runs from
// then.
func (t *Tracker) Started() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.started, t.last = true, t.now()
}

// Progressed is called each time the gateway answers the agent: a claim, or a reply the
// gateway took or refused with a code of the outbox.
func (t *Tracker) Progressed() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.last = t.now()
	LastProgress.Set(float64(t.last.Unix()))
}

// RoundEnded counts one round: claimed commands, then the round's error.
func (t *Tracker) RoundEnded(claimed int, err error) {
	switch {
	case err != nil:
		Rounds.WithLabelValues("failed").Inc()
	case claimed > 0:
		Rounds.WithLabelValues("delivered").Inc()
	default:
		Rounds.WithLabelValues("idle").Inc()
	}
}

// Check is the agent's readiness check: an error once the leader went the stale bound
// without an answer from the gateway.
func (t *Tracker) Check(*http.Request) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.started {
		return nil
	}
	if since := t.now().Sub(t.last); since > t.stale {
		return fmt.Errorf("the cell gateway has accepted no claim of the delivery agent and decided none of its replies for %s, more than %s", since.Truncate(time.Second), t.stale)
	}
	return nil
}
