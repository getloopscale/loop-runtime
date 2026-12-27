// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/operators/internal/deliveryagent"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// progress records what the agent told it.
type progress struct {
	mu       sync.Mutex
	started  int
	answers  int
	rounds   []int
	failures int
}

func (p *progress) Started() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.started++
}

func (p *progress) Progressed() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.answers++
}

func (p *progress) RoundEnded(claimed int, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rounds = append(p.rounds, claimed)
	if err != nil {
		p.failures++
	}
}

func (p *progress) answered() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.answers
}

// The agent's readiness rests on what it reports (#1395): every answer of the gateway, to
// a claim or to a reply, is progress, and a claim that failed, a reply whose outcome stayed
// unknown or a gateway that refuses the cell is none.
func TestAgentReportsEachAnswerOfTheGateway(t *testing.T) {
	p := &progress{}
	refusal := func(code string) error { return &cellapi.RefusalError{StatusCode: 409, Code: code} }
	g := &gateway{}
	a := newAgent(t, g, func(c *deliveryagent.Config) { c.Progress = p })

	if got := roundOn(t, a, g); len(got) != 0 || p.answered() != 1 {
		t.Fatalf("an empty claim: %d replies and %d answers, want the claim's answer only", len(got), p.answered())
	}

	e := newEnv(t, 1)
	roundOn(t, a, g, e.command(1, 1, "a"))
	if got := p.answered(); got != 3 {
		t.Fatalf("a claim and its acknowledgement: %d answers in all, want 3", got)
	}

	for _, code := range []string{cellapi.CodeClaimNotCurrent, cellapi.CodeUIDRetired} {
		g.mu.Lock()
		g.answers = []error{refusal(code)}
		g.mu.Unlock()
		before := p.answered()
		roundOn(t, a, g, newEnv(t, 1).command(1, 1, "b"))
		if got := p.answered() - before; got != 2 {
			t.Fatalf("a reply refused with %s: %d answers, want the claim's and the refusal's", code, got)
		}
	}

	g.mu.Lock()
	g.answers = []error{errLost, errLost, errLost}
	g.mu.Unlock()
	before := p.answered()
	roundOn(t, a, g, newEnv(t, 1).command(1, 1, "c"))
	if got := p.answered() - before; got != 1 {
		t.Fatalf("a reply whose outcome stayed unknown: %d answers, want the claim's only", got)
	}

	g.mu.Lock()
	g.answers = []error{refusal(cellapi.CodeForbidden)}
	g.batches = append(g.batches, []cellapi.Command{newEnv(t, 1).command(1, 1, "d")})
	g.mu.Unlock()
	before = p.answered()
	if _, err := a.Round(context.Background()); !errors.Is(err, deliveryagent.ErrNotServed) {
		t.Fatalf("Round with the cell refused = %v, want ErrNotServed", err)
	}
	if got := p.answered() - before; got != 1 {
		t.Fatalf("a reply that found the cell refused: %d answers, want the claim's only", got)
	}

	g.mu.Lock()
	g.claimErr = errLost
	g.mu.Unlock()
	before = p.answered()
	if _, err := a.Round(context.Background()); err == nil {
		t.Fatal("a failed claim ended the round without an error")
	}
	if got := p.answered() - before; got != 0 {
		t.Fatalf("a failed claim: %d answers, want none", got)
	}
}

// Start tells when the agent began, and each round it ran with how many commands it
// claimed and whether it failed.
func TestAgentReportsItsStartAndRounds(t *testing.T) {
	p := &progress{}
	g := &gateway{}
	e := newEnv(t, 1)
	g.batches = [][]cellapi.Command{{e.command(1, 1, "a")}, nil}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sleeps := 0
	a := newAgent(t, g, func(c *deliveryagent.Config) {
		c.Progress = p
		c.Sleep = func(context.Context, time.Duration) error {
			sleeps++
			switch sleeps {
			case 2:
				g.mu.Lock()
				g.claimErr = errLost
				g.mu.Unlock()
			case 3:
				cancel()
				return context.Canceled
			}
			return nil
		}
	})
	if err := a.Start(ctx); err != nil {
		t.Fatalf("Start = %v", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.started != 1 {
		t.Errorf("started %d times, want once", p.started)
	}
	if len(p.rounds) != 3 || p.rounds[0] != 1 || p.rounds[1] != 0 || p.rounds[2] != 0 || p.failures != 1 {
		t.Errorf("rounds %v with %d failures, want [1 0 0] and the last one failed", p.rounds, p.failures)
	}
}
