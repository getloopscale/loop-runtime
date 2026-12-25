// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package canary

import (
	"errors"
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/types"
)

// world is the cluster a sequence of decisions plays against: the weighted object (absent
// when uid is empty), the step its weights publish, and the step every router serves.
type world struct {
	uid     types.UID
	version int
	step    int
	served  int
	nextUID int
}

func (w *world) observe() Observation {
	if w.uid == "" {
		return Observation{Step: -1}
	}
	return Observation{Present: true, UID: w.uid, Version: fmt.Sprint(w.version), Step: w.step}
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

func newTrace(t *testing.T) *trace {
	return &trace{t: t, w: &world{step: -1, served: -1}, s: Started(Identity{}, testLast)}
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
		tr.w.step, tr.w.served = 0, -1
		tr.w.version++
		tr.s = tr.s.Creation().Bound(tr.w.uid)
	case Remove:
		tr.s = tr.s.Discarded(o.UID)
		tr.w.lose()
	case Publish:
		tr.w.step = d.Step
		tr.w.version++
	case Verify:
		if tr.w.served != d.Step {
			return d
		}
		s, err := tr.s.Certified(Evidence{Generation: tr.s.Generation, UID: o.UID, Version: o.Version, Step: d.Step}, o)
		if err != nil {
			tr.t.Fatalf("certify %+v: %v", d, err)
		}
		tr.s = s
	case Resume:
		tr.s = tr.s.Resumed()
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

// followsTheModel checks the guards of the model's weight patch and verification on every
// decision taken: in progress a step is published only from the certified one right below it;
// in the start and the recovery only the frozen step is published, only the frozen step is
// verified (VerifyEndpoints), and the recovery resumes only on the frozen step certified on
// the generation and object in force (GResumeExact).
func (tr *trace) followsTheModel() {
	tr.t.Helper()
	for i, d := range tr.taken {
		s, o := tr.before[i], tr.seen[i]
		recovering := s.Phase != PhaseProgress
		switch {
		case d.Kind == Publish && recovering && d.Step != s.Frozen:
			tr.t.Fatalf("decision %d published %d from %+v, want only the frozen step: %v", i, testSteps[d.Step], s, tr.taken)
		case d.Kind == Publish && !recovering && (!s.certified(o) || d.Step != o.Step+1):
			tr.t.Fatalf("decision %d published %d from %+v on %+v, want the step above a certified one: %v", i, testSteps[d.Step], s, o, tr.taken)
		case d.Kind == Verify && recovering && d.Step != s.Frozen:
			tr.t.Fatalf("decision %d verified %d from %+v, want only the frozen step: %v", i, testSteps[d.Step], s, tr.taken)
		case d.Kind == Resume && (o.Step != s.Frozen || !s.certified(o)):
			tr.t.Fatalf("decision %d resumed on %+v from %+v, want the frozen step certified: %v", i, o, s, tr.taken)
		}
	}
}

// The canary published 50 while 20 is the certified step, and the operator stopped before it
// certified 50. The weighted object then disappears, and disappears again during the
// recovery, once the recovery published 20 again. The canary comes back exactly to 20,
// certified on the recovery generation in force, before it publishes anything above 20, and
// evidence of an older generation never certifies a step.
func TestCanaryRecoversFromMissingWeightedService(t *testing.T) {
	tr := newTrace(t)
	tr.until(func(s State, _ Decision) bool { return s.Phase == PhaseProgress && s.Verified == 1 })
	twenty := Evidence{Generation: tr.s.Generation, UID: tr.w.uid, Version: tr.w.observe().Version, Step: 1}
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
	// The recovery recreates the object at step 0 and publishes 20 again; the object is lost
	// before 20 is certified on it.
	if d := tr.step(); d.Kind != Create {
		t.Fatalf("the recovery decided %+v, want to recreate the object", d)
	}
	tr.w.propagate()
	if d := tr.step(); d.Kind != Publish || d.Step != 1 {
		t.Fatalf("on the recreated object the recovery decided %+v, want to publish the frozen 20", d)
	}
	tr.w.lose()
	tr.until(func(s State, d Decision) bool { return d.Kind == RecordLoss })
	if tr.s.Frozen != 1 || tr.s.Generation != first+2 {
		t.Fatalf("after the second loss the state is %+v, want frozen at 20 and generation %d", tr.s, first+2)
	}

	// Until the routers serve 20 from the object recreated again, the evidence that they
	// served 20 in the first generation certifies nothing.
	tr.until(func(s State, d Decision) bool { return d.Kind == Publish })
	if _, err := tr.s.Certified(twenty, tr.w.observe()); err == nil {
		t.Fatalf("evidence %+v of an older generation certified a step of state %+v", twenty, tr.s)
	}

	tr.until(func(s State, _ Decision) bool { return s.Phase == PhaseProgress })
	if tr.s.Verified != 1 || tr.s.VerifiedGeneration != first+2 || tr.s.VerifiedUID != tr.w.uid {
		t.Fatalf("the canary resumed from %+v, want 20 certified on generation %d and object %s", tr.s, first+2, tr.w.uid)
	}
	tr.followsTheModel()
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

// The recovery verifies only the frozen step: on the recreated object, at step 0, it
// publishes the frozen step first, and step 0 is never certified in its place.
func TestRecoveryVerifiesOnlyTheFrozenStep(t *testing.T) {
	s := State{Phase: PhaseRecovering, Generation: 3, WeightedUID: "w3", Verified: 2, VerifiedGeneration: 2, VerifiedUID: "w2", Frozen: 2}
	if d := Next(s, Observation{Present: true, UID: "w3", Step: 0}); d.Kind != Publish || d.Step != 2 {
		t.Fatalf("on the recreated object at step 0 the recovery decided %v, want to publish the frozen 50", d)
	}
	if d := Next(s, Observation{Present: true, UID: "w3", Step: 2}); d.Kind != Verify || d.Step != 2 {
		t.Fatalf("on the frozen step published the recovery decided %v, want to verify 50", d)
	}
}

// Weights that are no step, written by anyone, are a loss: the canary does not know what the
// routers serve, and recovers from the testLast certified step.
func TestWeightsThatAreNoStepAreALoss(t *testing.T) {
	tr := newTrace(t)
	tr.until(func(s State, _ Decision) bool { return s.Phase == PhaseProgress && s.Verified == 1 })
	tr.w.step = -1
	if d := tr.step(); d.Kind != RecordLoss {
		t.Fatalf("the canary decided %+v on weights that are no step, want to record a loss", d)
	}
	if tr.s.Frozen != 1 {
		t.Fatalf("the loss froze %+v, want the certified 20", tr.s)
	}
}

// A step the operator would not have published is someone else's write: it is a loss, never
// verified, so a second writer cannot skip a step (GPublishBeforeAdvance). In progress the
// operator publishes only the step right above the certified one; in a recovery only the
// frozen step, on an object it created at step 0.
func TestStepTheOperatorDidNotPublishIsALoss(t *testing.T) {
	progress := State{Phase: PhaseProgress, Generation: 1, WeightedUID: "w1", Verified: 0, VerifiedGeneration: 1, VerifiedUID: "w1", Frozen: -1}
	recovering := State{Phase: PhaseRecovering, Generation: 2, WeightedUID: "w2", Verified: 1, VerifiedGeneration: 1, VerifiedUID: "w1", Frozen: 1}
	for _, tc := range []struct {
		name string
		s    State
		o    Observation
		want Kind
	}{
		{"100 straight from a certified 0", progress, Observation{Present: true, UID: "w1", Step: 3}, RecordLoss},
		{"50 straight from a certified 0", progress, Observation{Present: true, UID: "w1", Step: 2}, RecordLoss},
		{"the next step", progress, Observation{Present: true, UID: "w1", Step: 1}, Verify},
		{"50 in a recovery frozen at 20", recovering, Observation{Present: true, UID: "w2", Step: 2}, RecordLoss},
		{"the frozen step", recovering, Observation{Present: true, UID: "w2", Step: 1}, Verify},
	} {
		if d := Next(tc.s, tc.o); d.Kind != tc.want {
			t.Errorf("%s: the canary decided %v, want %s", tc.name, d, tc.want)
		}
	}
	back := progress
	back.Verified = 2
	if d := Next(back, Observation{Present: true, UID: "w1", Step: 0}); d.Kind != RecordLoss {
		t.Errorf("weights set back to 0 under a certified 50: the canary decided %v, want a loss", d)
	}
}

// An object of the weighted object's name that the state does not bind (one this operator
// created but crashed before binding, a late write of an older generation, or anyone's) is
// never bound or written to: it is removed, and the operator creates its own.
func TestUnboundObjectIsRemovedNeverBound(t *testing.T) {
	for _, s := range []State{Started(Identity{}, testLast), Started(Identity{}, testLast).Bound("w1").Lost(), Started(Identity{}, testLast).Creation()} {
		for _, o := range []Observation{
			{Present: true, UID: "orphan", Step: 0},
			{Present: true, UID: "anyone", Step: 2},
			{Present: true, UID: "odd", Step: -1},
		} {
			if d := Next(s, o); d.Kind != Remove || d.UID != o.UID {
				t.Errorf("unbound %+v: the canary decided %v on %+v, want to remove it", s, d, o)
			}
		}
		if d := Next(s, Observation{Step: -1}); !s.Creating && d.Kind != Create {
			t.Errorf("unbound %+v with no object: the canary decided %v, want to create it", s, d)
		}
	}
	// The removal opens a generation, so no binding decided before it lands, and the removal
	// is carried out again until the object is gone.
	s := Started(Identity{}, testLast)
	gone := s.Discarded("orphan")
	if gone.Generation != s.Generation+1 || gone.Removing != "orphan" {
		t.Errorf("the removal of the orphan left %+v, want a new generation removing it", gone)
	}
	if d := Next(gone, Observation{Present: true, UID: "orphan", Step: 0}); d.Kind != Remove {
		t.Errorf("with the removal recorded the canary decided %v, want to remove it again", d)
	}
}

// A creation recorded and never bound, whose object is gone, is a loss: the object may have
// been stored and served, so its generation is closed like any other (StoreWeighted then
// Lose in the model).
func TestCreationLostBeforeItsBindingIsALoss(t *testing.T) {
	s := Started(Identity{}, testLast).Creation()
	if d := Next(s, Observation{Step: -1}); d.Kind != RecordLoss {
		t.Fatalf("a recorded creation with no object: the canary decided %v, want a loss", d)
	}
	n := s.Lost()
	if n.Generation != s.Generation+1 || n.Creating || n.Phase != PhaseStarting || n.Frozen != 0 {
		t.Fatalf("after the loss of the creation the state is %+v, want a new generation, starting at step 0", n)
	}
}

// A certification holds for the version of the object it was taken on. Once the recovery
// certified the frozen step, step 0 is behind it: weights put back to 0 are someone else's
// write, a loss. A write that puts the frozen step back on the same object needs a new
// verification before the recovery resumes.
func TestCertificationHoldsForTheVersionItWasTakenOn(t *testing.T) {
	s := State{Phase: PhaseRecovering, Generation: 2, WeightedUID: "w2", Verified: 1, VerifiedGeneration: 2, VerifiedUID: "w2", VerifiedVersion: "5", Frozen: 1}
	if d := Next(s, Observation{Present: true, UID: "w2", Version: "6", Step: 0}); d.Kind != RecordLoss {
		t.Errorf("weights back to 0 after the frozen 20 was certified: the canary decided %v, want a loss", d)
	}
	if d := Next(s, Observation{Present: true, UID: "w2", Version: "7", Step: 1}); d.Kind != Verify || d.Step != 1 {
		t.Errorf("the frozen 20 written again: the canary decided %v, want to verify it again", d)
	}
	if d := Next(s, Observation{Present: true, UID: "w2", Version: "5", Step: 1}); d.Kind != Resume {
		t.Errorf("the frozen 20 certified on this version: the canary decided %v, want to resume", d)
	}
	if _, err := s.Certified(Evidence{Generation: 2, UID: "w2", Version: "5", Step: 1}, Observation{Present: true, UID: "w2", Version: "7", Step: 1}); err == nil {
		t.Errorf("evidence of version 5 certified version 7")
	}
}

// A loss before the first certification brings the start back to step 0, and the canary
// advances only from a step certified on the generation in force.
func TestLossDuringTheStartBringsBackStepZero(t *testing.T) {
	tr := newTrace(t)
	tr.until(func(s State, d Decision) bool { return d.Kind == Create })
	tr.w.lose()
	tr.until(func(s State, d Decision) bool { return d.Kind == RecordLoss })
	if tr.s.Phase != PhaseStarting || tr.s.Frozen != 0 {
		t.Fatalf("a loss during the start left %+v, want starting with step 0 frozen", tr.s)
	}
	tr.until(func(s State, _ Decision) bool { return s.Phase == PhaseProgress })
	if tr.s.Verified != 0 || tr.s.VerifiedGeneration != tr.s.Generation {
		t.Fatalf("the canary left the start from %+v, want step 0 certified on generation %d", tr.s, tr.s.Generation)
	}
	tr.followsTheModel()
}

// Each published step is certified before the next goes out, and the routers must serve it:
// a step the routers do not serve yet holds the canary where it is.
func TestEveryStepIsCertifiedBeforeTheNext(t *testing.T) {
	tr := newTrace(t)
	tr.until(func(s State, _ Decision) bool { return s.Verified == testLast && s.VerifiedGeneration == s.Generation })
	tr.followsTheModel()
	// A router that has not installed the publication holds the step.
	tr = newTrace(t)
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

// The testLast step certified is not the end: until the stable route moves to the candidate (a
// later step of the promotion), the weighted object still carries the traffic, so its loss
// is recovered like any other, back to the testLast step.
func TestLossAtTheLastStepIsRecovered(t *testing.T) {
	tr := newTrace(t)
	tr.until(func(s State, _ Decision) bool { return s.Verified == testLast && s.VerifiedGeneration == s.Generation })
	if d := tr.step(); d.Kind != Wait {
		t.Fatalf("at the testLast step certified the canary decided %v, want to wait for the stable route", d)
	}
	tr.w.lose()
	if d := tr.step(); d.Kind != RecordLoss {
		t.Fatalf("the canary decided %v on the loss of the object at the testLast step, want to record it", d)
	}
	if tr.s.Phase != PhaseRecovering || tr.s.Frozen != testLast {
		t.Fatalf("after the loss at the testLast step the state is %+v, want recovering, frozen at 100", tr.s)
	}
	tr.until(func(s State, _ Decision) bool { return s.Phase == PhaseProgress })
	if tr.s.Verified != testLast || tr.s.VerifiedGeneration != tr.s.Generation || tr.w.step != testLast {
		t.Fatalf("the recovery resumed from %+v with the object at %d, want 100 certified again", tr.s, tr.w.step)
	}
	tr.followsTheModel()
}

// A verification proves the step the object published when the routers were read; if the
// object moved since, the evidence certifies nothing.
func TestCertificationNeedsTheStepThatIsPublished(t *testing.T) {
	s := Started(Identity{}, testLast).Bound("w1")
	o := Observation{Present: true, UID: "w1", Version: "3", Step: 1}
	if _, err := s.Certified(Evidence{Generation: 1, UID: "w1", Version: "3", Step: 0}, o); err == nil {
		t.Fatalf("evidence of step 0 certified an object that publishes 20")
	}
	if got, err := s.Certified(Evidence{Generation: 1, UID: "w1", Version: "3", Step: 1}, o); err != nil || got.Verified != 1 {
		t.Fatalf("evidence of the step published did not certify it: %+v, %v", got, err)
	}
}

// A state change lands only on the state it was decided on: when the state moved between the
// decision and its commit (another reconcile went further, or recorded a loss), the change is
// refused, whatever it would have written.
func TestChangeLandsOnlyOnTheStateItWasDecidedOn(t *testing.T) {
	decided := State{Phase: PhaseProgress, Generation: 1, WeightedUID: "w1", Verified: -1, Frozen: -1}
	moved := decided
	moved.Verified, moved.VerifiedGeneration, moved.VerifiedUID = 1, 1, "w1"
	certifyZero := func(s State) (State, error) {
		return s.Certified(Evidence{Generation: 1, UID: "w1", Step: 0}, Observation{Present: true, UID: "w1", Step: 0})
	}
	got, err := commit(decided, moved, certifyZero)
	if !errors.Is(err, ErrStateMoved) || got != moved {
		t.Fatalf("a certification of 0 decided before 20 was certified landed: %+v, %v", got, err)
	}
	if got, err := commit(decided, decided, certifyZero); err != nil || got.Verified != 0 {
		t.Fatalf("a certification on the state it was decided on did not land: %+v, %v", got, err)
	}
}
