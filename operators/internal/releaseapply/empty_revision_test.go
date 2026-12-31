// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// The removal of an environment's last app: revision 2 holds no root and no object.

// emptySnapshot is a revision with nothing in it.
func emptySnapshot(t *testing.T) []byte {
	t.Helper()
	b, err := celldelivery.EncodeSnapshot(celldelivery.Snapshot{
		SchemaVersion: celldelivery.SnapshotSchemaVersion,
		Roots:         []celldelivery.SnapshotRoot{}, Objects: []celldelivery.SnapshotObject{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// emptyAfterServed confirms a served revision 1 and delivers the empty revision 2 over it,
// and returns the names of revision 1's roots.
func emptyAfterServed(t *testing.T) (*effectsFixture, []string) {
	t.Helper()
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return servedSnapshot(t, ns, digestA) }})
	f.applier.RouteConvergence = &heldRoutes{serves: 1}
	f.applyRead(t)
	f.recordOutcome(t, loopruntimev1.CandidateSucceeded)
	f.settle(t)
	if rec := f.record(t); rec.Confirmed != 1 || rec.Candidate != 0 {
		t.Fatalf("record confirmed %d candidate %d, want revision 1 confirmed", rec.Confirmed, rec.Candidate)
	}
	var first []string
	for name, root := range f.record(t).Roots {
		if root.Revision == 1 {
			first = append(first, name)
		}
	}
	if len(first) == 0 {
		t.Fatal("revision 1 made no root: the test proves nothing")
	}
	f.deliver(t, 2, emptySnapshot(t))
	return f, first
}

// ready is the release's Ready condition, for its generation.
func readyOf(t *testing.T, f *effectsFixture) *metav1.Condition {
	t.Helper()
	r := read(t, types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name})
	c := meta.FindStatusCondition(r.Status.Conditions, loopruntimev1.TypeReady)
	if c != nil && c.ObservedGeneration != r.Generation {
		return nil
	}
	return c
}

// An empty revision the API has not activated is only a candidate: however many passes run,
// it is Ready as Empty, nothing is confirmed and every root of the confirmed revision 1 keeps
// running. Given up on any outcome but success, revision 1 stays confirmed with all its roots.
func TestAnEmptyRevisionWithoutActivationRetiresNothing(t *testing.T) {
	for _, outcome := range []loopruntimev1.CandidateOutcomeValue{"", loopruntimev1.CandidateFailed, loopruntimev1.CandidateCancelled, loopruntimev1.CandidateSuperseded} {
		name := string(outcome)
		if name == "" {
			name = "no outcome"
		}
		t.Run(name, func(t *testing.T) {
			f, first := emptyAfterServed(t)
			kept := func(when string) {
				t.Helper()
				rec := f.record(t)
				if rec.Confirmed != 1 {
					t.Fatalf("%s: revision %d is confirmed, want revision 1", when, rec.Confirmed)
				}
				for _, name := range first {
					if st := rec.Roots[name].State; st != roots.StateRetained {
						t.Fatalf("%s: revision 1's root %s is %s, want Retained", when, name, st)
					}
				}
			}
			for pass := 0; pass < 6; pass++ {
				f.applyRead(t)
				kept("a pass of the empty revision 2")
			}
			if rec := f.record(t); rec.Candidate != 2 {
				t.Fatalf("record candidate %d, want the empty revision 2 prepared", rec.Candidate)
			}
			if c := readyOf(t, f); c == nil || c.Status != metav1.ConditionTrue || c.Reason != releaseapply.ReasonEmpty {
				t.Fatalf("Ready %+v, want True/%s", c, releaseapply.ReasonEmpty)
			}
			if outcome == "" {
				return
			}
			f.recordOutcome(t, outcome)
			f.settle(t)
			if rec := f.record(t); rec.Candidate != 0 || rec.Confirmed != 1 {
				t.Fatalf("record candidate %d confirmed %d, want the empty revision 2 given up", rec.Candidate, rec.Confirmed)
			}
			for pass := 0; pass < 6; pass++ {
				f.applyRead(t)
				kept("a pass after the empty revision 2 was given up")
			}
		})
	}
}

// Once the API activates the empty revision, the cell confirms it and retires every root of
// revision 1 through PlanRetire, the routes first: nothing is left serving.
func TestAConfirmedEmptyRevisionRetiresEveryRootOfTheOneBefore(t *testing.T) {
	f, first := emptyAfterServed(t)
	f.applyRead(t)
	if c := readyOf(t, f); c == nil || c.Status != metav1.ConditionTrue || c.Reason != releaseapply.ReasonEmpty {
		t.Fatalf("Ready %+v, want True/%s", c, releaseapply.ReasonEmpty)
	}
	f.recordOutcome(t, loopruntimev1.CandidateSucceeded)
	f.settle(t)
	if rec := f.record(t); rec.Confirmed != 2 || rec.Candidate != 0 {
		t.Fatalf("record confirmed %d candidate %d, want the empty revision 2 confirmed", rec.Confirmed, rec.Candidate)
	}
	ns := f.release.Namespace
	live := func() []string {
		var out []string
		for _, name := range first {
			if st := f.rootRecord(t, name).State; st != roots.StateTerminating && st != roots.StateGone {
				out = append(out, name+"="+string(st))
			}
		}
		return out
	}
	isRoutes := func(name string) bool { return strings.Contains(name, "-routes-") }
	if !slices.ContainsFunc(first, isRoutes) {
		t.Fatalf("revision 1 has no routes root among %v: the order is not checked", first)
	}
	for pass := 0; pass < 20 && len(live()) > 0; pass++ {
		f.applyRead(t)
		for _, name := range first {
			root := f.rootRecord(t, name)
			if !isRoutes(name) && root.State != roots.StateRetained {
				for _, other := range first {
					if st := f.rootRecord(t, other).State; isRoutes(other) && st == roots.StateRetained {
						t.Fatalf("root %s is %s while the routes root %s is still Retained", name, root.State, other)
					}
				}
			}
			// The garbage collector envtest does not run.
			if root.State == roots.StateTerminating {
				collectDeleted(t, ns, name)
			}
		}
	}
	if left := live(); len(left) > 0 {
		t.Fatalf("roots of revision 1 still kept after 20 passes of the confirmed empty revision 2: %v", left)
	}
	if left := routedServices(t, ns); len(left) > 0 {
		t.Fatalf("IngressRoutes still lead to %v once the empty revision 2 is confirmed", left)
	}
	if c := readyOf(t, f); c == nil || c.Status != metav1.ConditionTrue || c.Reason != releaseapply.ReasonEmpty {
		t.Fatalf("Ready %+v once revision 1 is retired, want True/%s", c, releaseapply.ReasonEmpty)
	}
}
