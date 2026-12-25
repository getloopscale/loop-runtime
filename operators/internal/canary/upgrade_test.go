// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package canary

import (
	"context"
	"errors"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// A promotion's state written by a newer operator, with a field this one does not know, as an
// operator rolled back in the middle of the promotion reads it. Writing the state back from
// this operator's State would drop that field, and the newer operator, back after the
// rollback, would go on without it (formal/delivery/OperatorUpgrade.tla, CheckLossless).
const stateOfANewerOperator = `{"phase":"Progress","identity":{"confirmedService":"svc-1","candidateService":"svc-2"},` +
	`"generation":1,"weightedUID":"uid-1","verified":1,"verifiedGeneration":1,"verifiedUID":"uid-1",` +
	`"verifiedVersion":"4","frozen":-1,"fieldOfANewerOperator":{"step":1}}`

func TestOlderOperatorRefusesAPromotionStateItCannotRead(t *testing.T) {
	ctx := context.Background()
	store := &barrier.Store{Client: fake.NewClientBuilder().Build(), Namespace: "loop-runtime-system", Exempt: []string{"kube-system"}}
	if err := store.Open(ctx, "env", 1, "app"); err != nil {
		t.Fatal(err)
	}
	c := &Canary{Writer: &barrier.Writer{Record: store, Environment: "env", Generation: 1},
		Promotion: Promotion{Namespace: "app", Name: "web", Confirmed: "srv-r1", Candidate: "srv-r2", Port: 80, Steps: testSteps}}
	if err := store.ChangeExtra(ctx, "env", func(_ barrier.Record, extra map[string]string) (bool, error) {
		extra[c.key()] = stateOfANewerOperator
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}

	if _, _, err := c.State(ctx); !errors.Is(err, ErrNewerState) {
		t.Errorf("State of a newer operator's state = %v, want %v", err, ErrNewerState)
	}
	err := live{c}.change(ctx, func(s State, _ bool) (State, error) { return s, nil })
	if !errors.Is(err, ErrNewerState) {
		t.Errorf("a change of a newer operator's state = %v, want %v", err, ErrNewerState)
	}
	r, err := store.Get(ctx, "env")
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Extra[c.key()]; got != stateOfANewerOperator {
		t.Errorf("the newer operator's state was written back as %s", got)
	}
}

// An operator upgrade or rollback hands the promotion to a new leader at any step. The new
// leader keeps nothing but what the cluster stores: it goes on from the step certified there,
// publishes no step before the one before it is certified, and neither restarts the promotion
// nor takes a step back, and certifies only the step it publishes
// (formal/delivery/OperatorUpgrade.tla: CheckPersistFirst, CheckAnalysisWeight and
// CanaryMonotone).
func TestNewLeaderGoesOnFromTheStoredStep(t *testing.T) {
	for handoff := 0; handoff < testLast; handoff++ {
		c, f := fakeCanary(t)
		run(t, c, f, certified(handoff))
		// A new process starts by recording the promotion, which leaves a started one as it is.
		next := other(c)
		if err := next.Start(context.Background()); err != nil {
			t.Fatalf("handoff at step %d: start: %v", handoff, err)
		}
		published := c.observe(f.obj, f.st.Generation).Step
		for i := 0; !certified(testLast)(*f.st); i++ {
			if i == 40 {
				t.Fatalf("handoff at step %d: no end after 40 reconciles: %+v", handoff, *f.st)
			}
			before := *f.st
			d, err := next.Reconcile(context.Background())
			if err != nil && !errors.Is(err, ErrNotServed) {
				t.Fatalf("handoff at step %d: reconcile: %v", handoff, err)
			}
			// The certification is the canary's analysis of a step: it judges only the step
			// the weighted object publishes (CheckAnalysisWeight).
			if d.Kind == Verify && d.Step != published {
				t.Fatalf("handoff at step %d: the new leader verified step %d with step %d published", handoff, d.Step, published)
			}
			if d.Kind == Publish && before.Verified != published {
				t.Fatalf("handoff at step %d: the new leader published step %d with step %d published and %d certified",
					handoff, d.Step, published, before.Verified)
			}
			step := next.observe(f.obj, f.st.Generation).Step
			if step < published {
				t.Fatalf("handoff at step %d: the new leader took the promotion back from step %d to %d", handoff, published, step)
			}
			published = step
			f.propagate(next)
		}
		if f.st.Generation != 1 || f.st.Losses != 0 {
			t.Errorf("handoff at step %d: the new leader restarted the promotion: generation %d, %d losses", handoff, f.st.Generation, f.st.Losses)
		}
	}
}
