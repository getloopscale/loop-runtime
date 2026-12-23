// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package canary

import (
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/types"
)

// world is the cluster a sequence of decisions plays against: the weighted object (absent
// when uid is empty), the step its weights publish, the recovery generation it was created
// for, and the step every router serves.
type world struct {
	uid        types.UID
	createdFor int64
	step       int
	served     int
	nextUID    int
}

func (w *world) observe() Observation {
	if w.uid == "" {
		return Observation{}
	}
	return Observation{Present: true, UID: w.uid, CreatedFor: w.createdFor, Step: w.step}
}

// lose deletes the weighted object from outside the operator.
func (w *world) lose() { w.uid, w.step, w.served = "", -1, -1 }

// propagate lets every router install what the object publishes.
func (w *world) propagate() { w.served = w.step }

// trace plays decisions against the world: each one's effect lands, and Verify passes only
// when every router serves the step it names. It returns the decisions taken.
type trace struct {
	t     *testing.T
	w     *world
	s     State
	taken []Decision
	// before and seen are the state and the observation each decision was taken on.
	before []State
	seen   []Observation
}

func (tr *trace) step() Decision {
	tr.t.Helper()
	o := tr.w.observe()
	d := Next(tr.s, o)
	tr.taken, tr.before, tr.seen = append(tr.taken, d), append(tr.before, tr.s), append(tr.seen, o)
	switch d.Kind {
	case RecordLoss:
		tr.s = tr.s.Lost()
	case Create:
		tr.w.nextUID++
		tr.w.uid = types.UID(fmt.Sprintf("uid-%d", tr.w.nextUID))
		tr.w.createdFor, tr.w.step, tr.w.served = tr.s.Generation, 0, -1
	case Bind:
		tr.s = tr.s.Bound(d.UID)
	case Remove:
		tr.w.lose()
	case Publish:
		tr.w.step = d.Step
	case Verify:
		if tr.w.served != d.Step {
			return d
		}
		s, err := tr.s.Certified(Evidence{Generation: tr.s.Generation, UID: o.UID, Step: d.Step}, o)
		if err != nil {
			tr.t.Fatalf("certify %+v: %v", d, err)
		}
		tr.s = s
	case Resume:
		tr.s = tr.s.Resumed()
	case Complete:
		tr.s = tr.s.Completed()
	}
	return d
}

// until steps, letting the routers install each publication, until stop holds or the trace
// runs long.
func (tr *trace) until(stop func(State, Decision) bool) {
	tr.t.Helper()
	for i := 0; i < 50; i++ {
		d := tr.step()
		tr.w.propagate()
		if stop(tr.s, d) {
			return
		}
	}
	tr.t.Fatalf("no stop after 50 decisions; state %+v, decisions %v", tr.s, tr.taken)
}

// The canary published 50 while 20 is the certified step, and the operator stopped before it
// certified 50. The weighted object then disappears, and disappears again during the
// recovery, after the recreated object was bound. The canary comes back exactly to 20,
// certified on the recovery generation in force, before it publishes anything above 20, and
// evidence of an older generation never certifies a step.
func TestCanaryRecoversFromMissingWeightedService(t *testing.T) {
	tr := &trace{t: t, w: &world{step: -1, served: -1}, s: Started()}
	tr.until(func(s State, _ Decision) bool { return s.Phase == PhaseProgress && s.Verified == 1 })
	twenty := Evidence{Generation: tr.s.Generation, UID: tr.w.uid, Step: 1}
	// The 50 step goes out and lands; the operator stops before it verifies it.
	if d := tr.step(); d.Kind != Publish || d.Step != 2 {
		t.Fatalf("after certifying 20 the canary decided %+v, want to publish 50", d)
	}
	tr.w.propagate()

	tr.w.lose()
	first := tr.s.Generation
	if d := tr.step(); d.Kind != RecordLoss {
		t.Fatalf("the canary decided %+v on a lost weighted object, want to record the loss", d)
	}
	if tr.s.Phase != PhaseRecovering || tr.s.Frozen != 1 || tr.s.Generation != first+1 {
		t.Fatalf("after the loss the state is %+v, want recovering, frozen at 20, generation %d", tr.s, first+1)
	}
	// The recovery recreates the object and certifies step 0 on it, then loses it again.
	tr.until(func(s State, d Decision) bool { return s.Verified == 0 && s.VerifiedGeneration == s.Generation })
	tr.w.lose()
	tr.until(func(s State, d Decision) bool { return d.Kind == RecordLoss })
	if tr.s.Frozen != 1 || tr.s.Generation != first+2 {
		t.Fatalf("after the second loss the state is %+v, want frozen at 20 and generation %d", tr.s, first+2)
	}

	// The recovery publishes 20 again. Until the routers serve it from the recreated object,
	// the evidence that they served 20 in the first generation certifies nothing.
	tr.until(func(s State, d Decision) bool { return d.Kind == Publish })
	if _, err := tr.s.Certified(twenty, tr.w.observe()); err == nil {
		t.Fatalf("evidence %+v of an older generation certified a step of state %+v", twenty, tr.s)
	}

	tr.until(func(s State, _ Decision) bool { return s.Phase == PhaseProgress })
	if tr.s.Verified != 1 || tr.s.VerifiedGeneration != first+2 || tr.s.VerifiedUID != tr.w.uid {
		t.Fatalf("the canary resumed from %+v, want 20 certified on generation %d and object %s", tr.s, first+2, tr.w.uid)
	}
	// Every resume happened on the frozen step, certified on its generation and object.
	for i, d := range tr.taken {
		if d.Kind == Resume && (tr.seen[i].Step != tr.before[i].Frozen || !tr.before[i].certified(tr.seen[i])) {
			t.Fatalf("decision %d resumed on %+v from %+v, want the frozen step certified: %v", i, tr.seen[i], tr.before[i], tr.taken)
		}
	}
	// No publication above 20 between the first loss and the resume.
	for _, d := range tr.taken[indexOf(tr.taken, RecordLoss):] {
		if d.Kind == Resume {
			break
		}
		if d.Kind == Publish && d.Step > 1 {
			t.Fatalf("the canary published step %d during the recovery: %v", d.Step, tr.taken)
		}
	}
	if d := tr.step(); d.Kind != Publish || d.Step != 2 {
		t.Fatalf("after the resume the canary decided %+v, want to publish 50", d)
	}
}

func indexOf(ds []Decision, kind Kind) int {
	for i, d := range ds {
		if d.Kind == kind {
			return i
		}
	}
	return len(ds)
}

// Weights that are no step, written by anyone, are a loss: the canary does not know what the
// routers serve, and recovers from the last certified step.
func TestWeightsThatAreNoStepAreALoss(t *testing.T) {
	tr := &trace{t: t, w: &world{step: -1, served: -1}, s: Started()}
	tr.until(func(s State, _ Decision) bool { return s.Phase == PhaseProgress && s.Verified == 1 })
	tr.w.step = -1
	if d := tr.step(); d.Kind != RecordLoss {
		t.Fatalf("the canary decided %+v on weights that are no step, want to record a loss", d)
	}
	if tr.s.Frozen != 1 {
		t.Fatalf("the loss froze %+v, want the certified 20", tr.s)
	}
}

// An object of the weighted object's name that this generation did not create (a late write
// of an older one, or anyone's) is never bound or written to: it is removed.
func TestObjectOfAnotherGenerationIsNeverBound(t *testing.T) {
	s := Started().Lost()
	for _, o := range []Observation{
		{Present: true, UID: "old", CreatedFor: s.Generation - 1, Step: 0},
		{Present: true, UID: "anyone", Step: 0},
		{Present: true, UID: "ours-moved", CreatedFor: s.Generation, Step: 1},
	} {
		if d := Next(s, o); d.Kind != Remove {
			t.Errorf("the canary decided %+v on %+v, want to leave it alone", d, o)
		}
	}
}

// A loss before the first certification brings the start back to step 0, and the canary
// advances only from a step certified on the generation in force.
func TestLossDuringTheStartBringsBackStepZero(t *testing.T) {
	tr := &trace{t: t, w: &world{step: -1, served: -1}, s: Started()}
	tr.until(func(s State, d Decision) bool { return d.Kind == Bind })
	tr.w.lose()
	tr.until(func(s State, d Decision) bool { return d.Kind == RecordLoss })
	if tr.s.Phase != PhaseStarting || tr.s.Frozen != 0 {
		t.Fatalf("a loss during the start left %+v, want starting with step 0 frozen", tr.s)
	}
	tr.until(func(s State, _ Decision) bool { return s.Phase == PhaseProgress })
	if tr.s.Verified != 0 || tr.s.VerifiedGeneration != tr.s.Generation {
		t.Fatalf("the canary left the start from %+v, want step 0 certified on generation %d", tr.s, tr.s.Generation)
	}
}

// Each published step is certified before the next goes out, and the routers must serve it:
// a step the routers do not serve yet holds the canary where it is.
func TestEveryStepIsCertifiedBeforeTheNext(t *testing.T) {
	tr := &trace{t: t, w: &world{step: -1, served: -1}, s: Started()}
	tr.until(func(s State, _ Decision) bool { return s.Phase == PhaseFull })
	for i, d := range tr.taken {
		if d.Kind == Publish && !tr.before[i].certified(tr.seen[i]) {
			t.Fatalf("decision %d published %d from %+v with %+v not certified: %v", i, Steps[d.Step], tr.seen[i], tr.before[i], tr.taken)
		}
		if d.Kind == Publish && tr.before[i].Phase == PhaseProgress && d.Step != tr.seen[i].Step+1 {
			t.Fatalf("decision %d published %d from %d: %v", i, Steps[d.Step], Steps[tr.seen[i].Step], tr.taken)
		}
	}
	// A router that has not installed the publication holds the step.
	tr = &trace{t: t, w: &world{step: -1, served: -1}, s: Started()}
	tr.until(func(s State, _ Decision) bool { return s.Phase == PhaseProgress })
	if d := tr.step(); d.Kind != Publish || d.Step != 1 {
		t.Fatalf("the canary decided %+v, want to publish 20", d)
	}
	for i := 0; i < 3; i++ {
		if d := tr.step(); d.Kind != Verify || d.Step != 1 || tr.s.Verified != 0 {
			t.Fatalf("with no router serving 20 the canary decided %+v and certified %d", d, tr.s.Verified)
		}
	}
}

// A verification proves the step the object published when the routers were read; if the
// object moved since, the evidence certifies nothing.
func TestCertificationNeedsTheStepThatIsPublished(t *testing.T) {
	s := Started().Bound("w1")
	o := Observation{Present: true, UID: "w1", CreatedFor: 1, Step: 1}
	if _, err := s.Certified(Evidence{Generation: 1, UID: "w1", Step: 0}, o); err == nil {
		t.Fatalf("evidence of step 0 certified an object that publishes 20")
	}
	if got, err := s.Certified(Evidence{Generation: 1, UID: "w1", Step: 1}, o); err != nil || got.Verified != 1 {
		t.Fatalf("evidence of the step published did not certify it: %+v, %v", got, err)
	}
}
