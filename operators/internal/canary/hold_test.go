// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package canary

import (
	"context"
	"errors"
	"testing"
)

// heldAt runs an analyzed promotion until the run of step ends Inconclusive and the hold is
// recorded: every step before it is certified on its own successful run.
func heldAt(t *testing.T, step int) (*Canary, *fakeCluster) {
	t.Helper()
	c, f := analyzedCanary(t)
	for k := 1; k < step; k++ {
		run(t, c, f, bound(k))
		f.judge(boundRun(t, c, f), RunSuccessful)
		run(t, c, f, certified(k))
	}
	run(t, c, f, bound(step))
	f.judge(boundRun(t, c, f), RunInconclusive)
	d, err := c.Reconcile(context.Background())
	if d.Kind != RecordHold || !errors.Is(err, ErrHeld) || errors.Is(err, ErrAnalysisFailed) {
		t.Fatalf("on an Inconclusive run of step %d the reconcile decided %v, %v; want to record a hold", step, d, err)
	}
	return c, f
}

// reconcileHeld reconciles n times and fails unless every reconcile decides Held, returns
// ErrHeld, and writes nothing.
func reconcileHeld(t *testing.T, c *Canary, f *fakeCluster, n int) {
	t.Helper()
	writes, before := len(f.writes), *f.st
	for i := 0; i < n; i++ {
		if d, err := c.Reconcile(context.Background()); d.Kind != Held || !errors.Is(err, ErrHeld) {
			t.Fatalf("a held promotion decided %v, %v; want to stay held", d, err)
		}
		f.propagate(c)
	}
	if len(f.writes) != writes || *f.st != before {
		t.Fatalf("a held promotion wrote %v, state %+v", f.writes[writes:], *f.st)
	}
}

// An AnalysisRun that ends Inconclusive, as the renderer's template does when the candidate
// gets no requests, holds the promotion for an administrator. It does not stop it: nothing
// records a failure for the caller to compensate. The hold names its reason, the step, the
// recovery generation and the run, the step certified before stays certified, and the
// weighted object keeps the held step. No reconcile writes while the promotion is held, not
// even when the held run is deleted: a run is asked for again only on the administrator's
// action.
func TestInconclusiveAnalysisHoldsThePromotion(t *testing.T) {
	c, f := heldAt(t, 2)
	held := f.st.Analysis.Run
	if want := (Hold{Reason: ReasonAnalysisInconclusive, Step: 2, Generation: 1, Run: held}); f.st.Held != want {
		t.Fatalf("the hold is %+v, want %+v", f.st.Held, want)
	}
	if f.st.Failed != "" || f.st.Verified != 1 || f.st.VerifiedGeneration != 1 {
		t.Fatalf("the hold changed the promotion's outcome or certification: %+v", *f.st)
	}
	if step := c.stepOf(f.obj, f.st.Generation); step != 2 {
		t.Fatalf("the held weighted object publishes step %d, want the held step 2", step)
	}
	runs := len(f.runs)
	reconcileHeld(t, c, f, 3)

	delete(f.runs, c.runName(held))
	reconcileHeld(t, c, f, 3)
	if len(f.runs) != runs-1 {
		t.Fatalf("a held promotion asked for a run: %d runs", len(f.runs))
	}
}

// A loss of the weighted object while the promotion is held is recovered as usual: a new
// generation recreates the object and publishes the step certified before the hold. The
// recovery asks for no run, and the promotion is still held, with the same hold, after it.
func TestHeldPromotionRecoversALossAndStaysHeld(t *testing.T) {
	c, f := heldAt(t, 2)
	hold, runs, asked := f.st.Held, len(f.runs), f.st.Runs
	f.deleteObject()
	for i := 0; i < 10; i++ {
		d, err := c.Reconcile(context.Background())
		if err != nil && !errors.Is(err, ErrHeld) && !errors.Is(err, ErrNotServed) {
			t.Fatalf("the recovery of a held promotion decided %v, %v", d, err)
		}
		f.propagate(c)
	}
	if f.obj == nil || f.st.Generation != 2 || c.stepOf(f.obj, f.st.Generation) != 1 {
		t.Fatalf("the loss was not recovered to the certified step 1 in generation 2: object %v, state %+v", f.obj, *f.st)
	}
	if f.st.Held != hold || f.st.Phase != PhaseRecovering || len(f.runs) != runs {
		t.Fatalf("the recovery left the hold %+v (was %+v), phase %s, %d runs (were %d)", f.st.Held, hold, f.st.Phase, len(f.runs), runs)
	}
	if f.st.Runs != asked || f.st.Analysis != (Analysis{}) {
		t.Fatalf("the recovery of a held promotion asked for a run: %d runs asked (were %d), analysis %+v", f.st.Runs, asked, f.st.Analysis)
	}
	reconcileHeld(t, c, f, 3)
}

// An administrator continues a held promotion with a new revision of it that names the hold.
// Only that action asks for a new run of the held step, and only once: reconciles without it
// create nothing, a continue that names another hold continues nothing, and the continue that
// was spent does not continue the next hold. After a continue, the new run judges the step.
func TestContinueAsksForANewRunOnlyOnTheAdministratorsAction(t *testing.T) {
	c, f := heldAt(t, 1)
	first := f.st.Held
	reconcileHeld(t, c, f, 3)

	for _, other := range []Hold{
		{Reason: first.Reason, Step: first.Step, Generation: first.Generation, Run: first.Run + 1},
		{Reason: first.Reason, Step: first.Step + 1, Generation: first.Generation, Run: first.Run},
		{Reason: first.Reason, Step: first.Step, Generation: first.Generation + 1, Run: first.Run},
	} {
		c.Promotion.Continue = other
		reconcileHeld(t, c, f, 2)
	}

	c.Promotion.Continue = first
	if d, err := c.Reconcile(context.Background()); d.Kind != Continue || err != nil {
		t.Fatalf("on the administrator's continue the reconcile decided %v, %v", d, err)
	}
	if f.st.Held != (Hold{}) {
		t.Fatalf("the continue left the hold %+v", f.st.Held)
	}
	run(t, c, f, bound(1))
	second := boundRun(t, c, f)
	if second == c.runName(first.Run) {
		t.Fatalf("the continue reused the held run %s", second)
	}
	writes := len(f.writes)
	for i := 0; i < 3; i++ {
		if d, err := c.Reconcile(context.Background()); d.Kind != AwaitAnalysis || err != nil {
			t.Fatalf("while the new run runs the reconcile decided %v, %v", d, err)
		}
	}
	if len(f.writes) != writes {
		t.Fatalf("the continue asked for more than one run: %v", f.writes[writes:])
	}

	f.judge(second, RunInconclusive)
	if d, err := c.Reconcile(context.Background()); d.Kind != RecordHold || !errors.Is(err, ErrHeld) {
		t.Fatalf("on the second Inconclusive run the reconcile decided %v, %v", d, err)
	}
	if f.st.Held.Run == first.Run {
		t.Fatalf("the second hold names the first run: %+v", f.st.Held)
	}
	reconcileHeld(t, c, f, 3)

	c.Promotion.Continue = f.st.Held
	run(t, c, f, func(s State) bool { return s.Held == (Hold{}) && bound(1)(s) })
	f.judge(boundRun(t, c, f), RunSuccessful)
	run(t, c, f, certified(1))
}

// A continue after a loss resumes the recovery the hold kept waiting: the frozen step is
// judged by a run of its own, then the held step by a new run.
func TestContinueAfterALossResumesTheRecovery(t *testing.T) {
	c, f := heldAt(t, 2)
	hold := f.st.Held
	f.deleteObject()
	for i := 0; i < 10; i++ {
		if _, err := c.Reconcile(context.Background()); err != nil && !errors.Is(err, ErrHeld) && !errors.Is(err, ErrNotServed) {
			t.Fatal(err)
		}
		f.propagate(c)
	}
	c.Promotion.Continue = hold
	run(t, c, f, func(s State) bool { return s.Generation == 2 && bound(1)(s) })
	f.judge(boundRun(t, c, f), RunSuccessful)
	run(t, c, f, bound(2))
	if f.st.Generation != 2 || f.st.Analysis.Run == hold.Run {
		t.Fatalf("the held step is judged by %+v in generation %d", f.st.Analysis, f.st.Generation)
	}
	f.judge(boundRun(t, c, f), RunSuccessful)
	run(t, c, f, certified(2))
}
