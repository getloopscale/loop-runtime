// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliverydecision

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// gatedStore holds each request until the test lets it go, and counts how many are held at
// once.
type gatedStore struct {
	noRenders
	envs    []string
	arrived chan string
	release chan struct{}

	mu       sync.Mutex
	held     int
	mostHeld int
}

func (s *gatedStore) EnvironmentsToDecide(_ context.Context, after string, limit int) ([]string, error) {
	var out []string
	for _, e := range s.envs {
		if e > after && len(out) < limit {
			out = append(out, e)
		}
	}
	return out, nil
}

func (s *gatedStore) RequestCertification(_ context.Context, env string) (ports.DeliveryCertificationRequest, error) {
	s.mu.Lock()
	s.held++
	s.mostHeld = max(s.mostHeld, s.held)
	s.mu.Unlock()
	s.arrived <- env
	<-s.release
	s.mu.Lock()
	s.held--
	s.mu.Unlock()
	return ports.DeliveryCertificationRequest{ID: "req-" + env, EnvironmentUID: env}, nil
}

func (s *gatedStore) Activate(_ context.Context, env, _ string) (ports.DeliveryDecision, error) {
	return ports.DeliveryDecision{Outcome: ports.DeliveryDecisionActivated}, nil
}

// The gated store has no starting operation.
type noRenders struct{}

func (noRenders) EnvironmentsToRender(context.Context, string, int) ([]string, error) {
	return nil, nil
}
func (noRenders) RenderInput(context.Context, string) (ports.DeliveryRenderInput, bool, error) {
	return ports.DeliveryRenderInput{}, false, nil
}
func (noRenders) RecordRender(context.Context, ports.DeliveryRenderInput, []byte) (ports.DeliveryRenderOutcome, int64, error) {
	return "", 0, errors.New("nothing starts")
}
func (noRenders) FailRender(context.Context, ports.DeliveryRenderInput, string) (ports.DeliveryRenderOutcome, error) {
	return "", errors.New("nothing starts")
}

// A pass decides at most Concurrency environments at once: with that many held, it starts no
// other, and a pass whose context ends then has started those alone.
func TestADecisionPassDecidesAtMostConcurrencyEnvironmentsAtOnce(t *testing.T) {
	const concurrency, total = 2, 6
	s := &gatedStore{arrived: make(chan string, total), release: make(chan struct{})}
	for i := range total {
		s.envs = append(s.envs, fmt.Sprintf("env-%d", i))
	}
	w := &Worker{Store: s, Concurrency: concurrency}
	ctx, cancel := context.WithCancel(context.Background())
	type outcome struct {
		results []Result
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		results, err := w.Pass(ctx)
		done <- outcome{results, err}
	}()
	for range concurrency {
		<-s.arrived
	}
	cancel()
	close(s.release)
	o := <-done
	if len(o.results) != concurrency {
		t.Fatalf("pass started %d environments (%v), want %d", len(o.results), o.err, concurrency)
	}
	if extra := len(s.arrived); extra != 0 || s.mostHeld != concurrency {
		t.Fatalf("%d more requests arrived and %d were held at once, want none and %d", extra, s.mostHeld, concurrency)
	}
}

func (s *gatedStore) FailOnProgressDeadline(context.Context, string, string) (ports.DeliveryDecision, error) {
	return ports.DeliveryDecision{Outcome: ports.DeliveryDecisionWithinDeadline}, nil
}

// scriptedStore decides one environment as decision says, answers the deadline with
// deadline, and records the operations whose deadline it was asked.
type scriptedStore struct {
	noRenders
	decision ports.DeliveryDecision
	deadline ports.DeliveryDecision
	asked    []string
}

func (s *scriptedStore) EnvironmentsToDecide(_ context.Context, after string, _ int) ([]string, error) {
	if after != "" {
		return nil, nil
	}
	return []string{"env-1"}, nil
}

func (s *scriptedStore) RequestCertification(_ context.Context, env string) (ports.DeliveryCertificationRequest, error) {
	return ports.DeliveryCertificationRequest{ID: "req-1", EnvironmentUID: env, OperationID: "op-1"}, nil
}

func (s *scriptedStore) Activate(context.Context, string, string) (ports.DeliveryDecision, error) {
	return s.decision, nil
}

func (s *scriptedStore) FailOnProgressDeadline(_ context.Context, _, operationID string) (ports.DeliveryDecision, error) {
	s.asked = append(s.asked, operationID)
	return s.deadline, nil
}

// A decision that leaves the operation in flight for a reason the cell reported (not Ready,
// negative, or a request that expired) asks the progress deadline of the operation the
// decision named; a terminal decision, one on an operation that ended or was replaced, or a
// cell not observed asks nothing. A failure is the pass's decision.
func TestTheDecisionWorkerAsksForTheDeadlineOnlyWhenNotCertified(t *testing.T) {
	failed := ports.DeliveryDecision{Outcome: ports.DeliveryDecisionFailed, OperationID: "op-1", Revision: 3, Reason: "component web is Progressing"}
	within := ports.DeliveryDecision{Outcome: ports.DeliveryDecisionWithinDeadline, OperationID: "op-1", Revision: 3}
	for _, c := range []struct {
		outcome ports.DeliveryDecisionOutcome
		asks    bool
	}{
		{ports.DeliveryDecisionNotReady, true},
		{ports.DeliveryDecisionNegative, true},
		{ports.DeliveryDecisionExpired, true},
		{ports.DeliveryDecisionActivated, false},
		{ports.DeliveryDecisionCancelled, false},
		{ports.DeliveryDecisionSuperseded, false},
		{ports.DeliveryDecisionStale, false},
		{ports.DeliveryDecisionObservationUnavailable, false},
	} {
		for _, deadline := range []ports.DeliveryDecision{failed, within} {
			t.Run(string(c.outcome)+"/"+string(deadline.Outcome), func(t *testing.T) {
				decision := ports.DeliveryDecision{Outcome: c.outcome, OperationID: "op-1", Revision: 3}
				s := &scriptedStore{decision: decision, deadline: deadline}
				results, err := (&Worker{Store: s}).Pass(context.Background())
				if err != nil || len(results) != 1 {
					t.Fatalf("pass = %+v, %v; want one result", results, err)
				}
				r := results[0]
				if !c.asks {
					if len(s.asked) != 0 || r.Decision != decision || r.Deadline != (ports.DeliveryDecision{}) {
						t.Fatalf("after %s the pass asked the deadline of %v and gave %+v; want no question and the decision", c.outcome, s.asked, r)
					}
					return
				}
				if len(s.asked) != 1 || s.asked[0] != "op-1" {
					t.Fatalf("after %s the pass asked the deadline of %v, want op-1 once", c.outcome, s.asked)
				}
				want := decision
				if deadline.Outcome == ports.DeliveryDecisionFailed {
					want = deadline
				}
				if r.Err != nil || r.Decision != want || r.Deadline != deadline {
					t.Fatalf("after %s and %s the pass gave %+v, want decision %+v and deadline %+v", c.outcome, deadline.Outcome, r, want, deadline)
				}
			})
		}
	}
}

// An error of the deadline is the pass's error for the environment, with the decision kept.
func TestADeadlineErrorIsThePassError(t *testing.T) {
	s := &erringDeadlineStore{scriptedStore{decision: ports.DeliveryDecision{Outcome: ports.DeliveryDecisionNegative, OperationID: "op-1"}}}
	results, err := (&Worker{Store: s}).Pass(context.Background())
	if err != nil || len(results) != 1 {
		t.Fatalf("pass = %+v, %v; want one result", results, err)
	}
	if r := results[0]; r.Err == nil || r.Decision.Outcome != ports.DeliveryDecisionNegative {
		t.Fatalf("result = %+v, want the deadline's error and the negative decision", r)
	}
}

type erringDeadlineStore struct{ scriptedStore }

func (s *erringDeadlineStore) FailOnProgressDeadline(context.Context, string, string) (ports.DeliveryDecision, error) {
	return ports.DeliveryDecision{}, fmt.Errorf("the database refused")
}
