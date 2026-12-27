// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// An activation needs a fresh certification (plan section 4.4, #1094 part (d);
// formal/delivery/ActivationDecision.tla). Each case is a way the evidence can be stale at
// the instant of the decision: the decision on it activates nothing and says why, and a
// fresh status of the same revision, read after a current request, then activates it, so
// the case is refused by the guard it names and not by the fixture. The last case is the
// asynchronous window the decision allows: what the cell reports after the activation
// does not undo it.
func TestActivationRequiresFreshCertification(t *testing.T) {
	// fresh reports a new report of session s and the revision Ready in it, then decides
	// on r, which must still be current: the revision activates.
	fresh := func(t *testing.T, f decisionFixture, env ports.DeliveryEnvironment, op string, rev int64,
		r ports.DeliveryCertificationRequest, s string, seq int64) {
		t.Helper()
		f.observe(t, "cell-0", s, seq)
		f.ready(t, env, rev, s, seq, "web")
		f.wantDecision(t, env, r, ports.DeliveryDecisionActivated)
		f.ended(t, env, op, "succeeded", 1)
		if got := f.activeRevision(t, env); got == nil || *got != rev {
			t.Fatalf("active revision = %v, want %d", got, rev)
		}
	}

	// ActivationDecision -without-validity: evidence past the request's validity.
	t.Run("expired evidence", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "fresh-expired", "web")
		s := uuid.NewString()
		f.observe(t, "cell-0", s, 1)
		r := f.request(t, env)
		f.ready(t, env, rev, s, 1, "web")
		f.age(t, env, ports.DefaultCertificationValidity+time.Second)
		f.wantDecision(t, env, r, ports.DeliveryDecisionExpired)
		f.ended(t, env, op, "in_flight", 0)
		fresh(t, f, env, op, rev, f.request(t, env), s, 2)
	})

	// ActivationDecision -without-latest: a Ready status overtaken by a newer negative one.
	t.Run("a newer negative status", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "fresh-negative", "web")
		s := uuid.NewString()
		f.observe(t, "cell-0", s, 1)
		r := f.request(t, env)
		f.ready(t, env, rev, s, 1, "web")
		f.observe(t, "cell-0", s, 2)
		f.statusIn(t, env, "uid-1", s, 2, true, component(env, rev, "web", "Stalled"))
		f.wantDecision(t, env, r, ports.DeliveryDecisionNegative)
		f.ended(t, env, op, "in_flight", 0)
		fresh(t, f, env, op, rev, r, s, 3)
	})

	// ActivationDecision -without-session: a request issued before the cell reconnected.
	t.Run("a request before the reconnection", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "fresh-reconnect", "web")
		f.observe(t, "cell-0", uuid.NewString(), 1)
		r := f.request(t, env)
		next := uuid.NewString()
		f.observe(t, "cell-0", next, 1)
		f.ready(t, env, rev, next, 1, "web")
		f.wantDecision(t, env, r, ports.DeliveryDecisionSuperseded)
		f.ended(t, env, op, "in_flight", 0)
		fresh(t, f, env, op, rev, f.request(t, env), next, 2)
	})

	// ActivationDecision -without-uid: a Ready status of another release than the one the
	// acknowledgement read back.
	t.Run("a change of the release's UID", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "fresh-uid", "web")
		s := uuid.NewString()
		f.observe(t, "cell-0", s, 1)
		r := f.request(t, env)
		f.statusIn(t, env, "uid-2", s, 1, true, component(env, rev, "web", "Ready"))
		f.wantDecision(t, env, r, ports.DeliveryDecisionNotReady)
		f.ended(t, env, op, "in_flight", 0)
		fresh(t, f, env, op, rev, r, s, 2)
	})

	// ActivationDecision -without-fresh: a status the network held back, read before the
	// request and delivered after it, is refused; one accepted before the request
	// certifies nothing either.
	t.Run("a status delayed by the network", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "fresh-delayed", "web")
		s := uuid.NewString()
		f.observe(t, "cell-0", s, 1)
		st := f.status(t, env, "uid-1", f.version(t, env), rev, true)
		st.SessionID, st.ReportSeq, st.Components = s, 1, []ports.DeliveryComponent{component(env, rev, "web", "Ready")}
		r := f.request(t, env)
		if _, err := f.agent.ReportStatus(context.Background(), st); !errors.Is(err, ports.ErrDeliveryStatusStale) {
			t.Fatalf("a status read before the request: %v, want ErrDeliveryStatusStale", err)
		}
		f.wantDecision(t, env, r, ports.DeliveryDecisionNotReady)
		f.ended(t, env, op, "in_flight", 0)
		fresh(t, f, env, op, rev, r, s, 2)
	})
	t.Run("a status accepted before the request", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "fresh-before", "web")
		s := uuid.NewString()
		f.observe(t, "cell-0", s, 1)
		f.ready(t, env, rev, s, 1, "web")
		r := f.request(t, env)
		f.wantDecision(t, env, r, ports.DeliveryDecisionNotReady)
		f.ended(t, env, op, "in_flight", 0)
		fresh(t, f, env, op, rev, r, s, 2)
	})

	// ActivationDecision -without-fail-lock: the decision races a message of the cell
	// still in its transaction. It waits for it and decides on what committed: the cell
	// observed, the revision activated.
	t.Run("a race with the commit of a message", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "fresh-race", "web")
		s := uuid.NewString()
		f.observe(t, "cell-0", s, 1)
		r := f.request(t, env)
		f.ready(t, env, rev, s, 1, "web")
		f.elapse(t, "cell-0", observationTimeout+time.Second)
		ctx := context.Background()
		held, holder := f.beginAdmin(t)
		if _, err := held.Exec(ctx, `UPDATE delivery_cell_observations SET seen_at = clock_timestamp(),
			clock_high_water = GREATEST(clock_high_water, clock_timestamp()) WHERE cell_id = 'cell-0'`); err != nil {
			t.Fatal(err)
		}
		type answer struct {
			d   ports.DeliveryDecision
			err error
		}
		done := make(chan answer, 1)
		go func() {
			d, err := f.activator.Activate(ctx, env.UID, r.ID)
			done <- answer{d, err}
		}()
		f.waitBlockedCount(t, holder, 1)
		if err := held.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if a := <-done; a.err != nil || a.d.Outcome != ports.DeliveryDecisionActivated {
			t.Fatalf("decision after the message committed = %+v, %v; want activated", a.d, a.err)
		}
		f.ended(t, env, op, "succeeded", 1)
	})

	// The asynchronous window: a degradation the cell reports after the decision is not
	// undone by it. The revision stays ACTIVE, the operation keeps its one terminal, and no
	// request is issued for an environment with nothing in flight.
	t.Run("a degradation after the activation", func(t *testing.T) {
		f := newDecisionFixture(t)
		env, op, rev := f.newDeployed(t, "fresh-window", "web")
		s := uuid.NewString()
		f.observe(t, "cell-0", s, 1)
		fresh(t, f, env, op, rev, f.request(t, env), s, 2)
		f.observe(t, "cell-0", s, 3)
		f.statusIn(t, env, "uid-1", s, 3, false, component(env, rev, "web", "Stalled"))
		f.ended(t, env, op, "succeeded", 1)
		if got := f.activeRevision(t, env); got == nil || *got != rev {
			t.Fatalf("active revision after the degradation = %v, want %d", got, rev)
		}
		if r, err := f.activator.RequestCertification(context.Background(), env.UID); !errors.Is(err, ports.ErrDeliveryOperationNotInFlight) {
			t.Fatalf("a request after the activation = %+v, %v; want ErrDeliveryOperationNotInFlight", r, err)
		}
	})
}
