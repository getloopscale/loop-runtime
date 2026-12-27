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
