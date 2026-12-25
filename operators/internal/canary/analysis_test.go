// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package canary

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// analysisSpec is the spec of the AnalysisRun of each step in these tests.
func analysisSpec() map[string]any {
	return map[string]any{"metrics": []any{map[string]any{
		"name":     "success-rate",
		"provider": map[string]any{"web": map[string]any{"url": "http://metrics.test/"}},
	}}}
}

// analyzedCanary is a started promotion whose steps are judged by an AnalysisRun.
func analyzedCanary(t *testing.T) (*Canary, *fakeCluster) {
	c, f := fakeCanary(t)
	c.Promotion.Analysis = analysisSpec()
	return c, f
}

// bound tells whether the analysis of step in the state's generation has its run bound.
func bound(step int) func(State) bool {
	return func(s State) bool {
		return s.Analysis.RunUID != "" && s.Analysis.Evidence.Step == step && s.Analysis.Evidence.Generation == s.Generation
	}
}

// boundRun is the name of the run the state's analysis binds.
func boundRun(t *testing.T, c *Canary, f *fakeCluster) string {
	t.Helper()
	name := c.runName(f.st.Analysis.Run)
	if r := f.runs[name]; r == nil || r.GetUID() != f.st.Analysis.RunUID {
		t.Fatalf("the state binds run %d (%s), which is not in the cluster: %+v", f.st.Analysis.Run, f.st.Analysis.RunUID, *f.st)
	}
	return name
}

// A step is certified only on the success of the AnalysisRun created for it, in the recovery
// generation in force, after the routers served it (ApplyDesign.tla: StartAnalysis,
// DeliverAnalysis of cn.old, AnalysisMatches under GAnalysisCurrent and GResultBound, then
// CommitVerified). The run of 20 started before a loss delivers its success during the
// recovery, and the recovery's 20 is still not certified until its own run succeeds. Step 0,
// where the candidate takes no traffic, is certified without a run.
func TestStepIsCertifiedOnlyOnItsOwnAnalysis(t *testing.T) {
	c, f := analyzedCanary(t)
	f.after["createRun"] = func() {
		if !maps.Equal(f.served, c.Promotion.Weights(1, f.st.Generation)) {
			t.Errorf("the run of 20 was created while the routers served %v", f.served)
		}
	}
	run(t, c, f, bound(1))
	if f.st.Verified != 0 || f.st.VerifiedGeneration != 1 {
		t.Fatalf("before the first run 0 is not certified: %+v", *f.st)
	}
	if len(f.runs) != 1 {
		t.Fatalf("step 0 was analyzed: runs %v", maps.Keys(f.runs))
	}
	old := boundRun(t, c, f)

	f.deleteObject()
	run(t, c, f, func(s State) bool { return s.Generation > 1 && bound(1)(s) })
	current := boundRun(t, c, f)
	if current == old {
		t.Fatalf("the recovery's analysis reuses the run of the generation before: %s", old)
	}

	f.judge(old, "Successful")
	for i := 0; i < 5; i++ {
		d, err := c.Reconcile(context.Background())
		if err != nil {
			t.Fatalf("with the old run successful the recovery decided %v, %v", d, err)
		}
		if f.st.Verified == 1 && f.st.VerifiedGeneration == f.st.Generation {
			t.Fatalf("the success of the run of generation 1 certified 20 in generation %d", f.st.Generation)
		}
		f.propagate(c)
	}

	f.judge(current, "Successful")
	run(t, c, f, certified(1))
	if f.st.Analysis != (Analysis{}) {
		t.Fatalf("the certification left the analysis %+v", f.st.Analysis)
	}
}

// An AnalysisRun that fails, or ends in error, stops the promotion for good: no write to the
// weighted object follows, not even the recovery of a loss, and the failure stays in the state
// for the caller to compensate. An Inconclusive run holds the promotion instead
// (TestInconclusiveAnalysisHoldsThePromotion).
func TestFailedAnalysisStopsThePromotion(t *testing.T) {
	for _, phase := range []string{RunFailed, RunError} {
		c, f := analyzedCanary(t)
		run(t, c, f, bound(1))
		f.judge(boundRun(t, c, f), phase)
		if _, err := c.Reconcile(context.Background()); !errors.Is(err, ErrAnalysisFailed) {
			t.Fatalf("%s: the reconcile returned %v, want %v", phase, err, ErrAnalysisFailed)
		}
		if f.st.Failed != phase || f.st.Verified != 0 {
			t.Fatalf("%s: the state after the failure is %+v", phase, *f.st)
		}
		f.deleteObject()
		writes, before := len(f.writes), *f.st
		for i := 0; i < 3; i++ {
			if d, err := c.Reconcile(context.Background()); d.Kind != Stop || !errors.Is(err, ErrAnalysisFailed) {
				t.Fatalf("%s: after the failure the reconcile decided %v, %v; want to stop", phase, d, err)
			}
		}
		if len(f.writes) != writes || *f.st != before {
			t.Fatalf("%s: after the failure the promotion wrote %v", phase, f.writes[writes:])
		}
	}
}

// A run created and never bound, because the operator stopped in between, is never bound and
// never judges a step: the next reconcile asks for another run and deletes the orphan on
// condition of its UID and resourceVersion.
func TestUnboundAnalysisRunIsRemovedNeverBound(t *testing.T) {
	c, f := analyzedCanary(t)
	run(t, c, f, func(s State) bool { return s.Analysis.Run != 0 })
	f.after["createRun"] = func() { f.failNext["change"] = errors.New("the operator stops") }
	if d, err := c.Reconcile(context.Background()); d.Kind != StartAnalysis || err == nil {
		t.Fatalf("the reconcile decided %v, %v; want a creation of the run whose binding fails", d, err)
	}
	orphan := c.runName(f.st.Analysis.Run)
	orphanUID := f.runs[orphan].GetUID()
	f.judge(orphan, "Successful")
	if d, err := c.Reconcile(context.Background()); d.Kind != RemoveRun || err != nil || f.runs[orphan] != nil {
		t.Fatalf("on the orphan run the reconcile decided %v, %v; want to remove it", d, err)
	}
	if f.st.Verified == 1 {
		t.Fatalf("the orphan run certified 20")
	}
	if d, err := c.Reconcile(context.Background()); d.Kind != StartAnalysis || err != nil || f.st.Analysis.RunUID == "" || f.st.Analysis.RunUID == orphanUID {
		t.Fatalf("after the removal the reconcile decided %v, %v with analysis %+v; want a new run bound", d, err, f.st.Analysis)
	}
}

// The result is the bound run's own: a run of the same name that replaced it judges nothing,
// however it ended, and the operator asks for another run (GResultBound).
func TestReplacedAnalysisRunCertifiesNothing(t *testing.T) {
	c, f := analyzedCanary(t)
	run(t, c, f, bound(1))
	name := boundRun(t, c, f)
	delete(f.runs, name)
	impostor := &unstructured.Unstructured{}
	impostor.SetName(name)
	if err := f.createRun(context.Background(), impostor); err != nil {
		t.Fatal(err)
	}
	f.judge(name, "Successful")
	if d, err := c.Reconcile(context.Background()); d.Kind != RenewRun || err != nil {
		t.Fatalf("on the replaced run the reconcile decided %v, %v; want to ask for another", d, err)
	}
	if f.st.Verified == 1 || f.runs[name] == nil {
		t.Fatalf("the replaced run certified 20 or was deleted: %+v", *f.st)
	}
	run(t, c, f, bound(1))
	f.judge(boundRun(t, c, f), "Successful")
	run(t, c, f, certified(1))
}

// The analysis judges the version of the weighted object the routers were proven to serve: a
// write that puts the same weights back makes another version, whose step is verified and
// analyzed again, and the success of the first run certifies nothing (GAnalysisCurrent).
func TestAnalysisOfAnotherVersionCertifiesNothing(t *testing.T) {
	c, f := analyzedCanary(t)
	run(t, c, f, bound(1))
	first := boundRun(t, c, f)
	rewritten := f.obj.DeepCopy()
	if err := f.update(context.Background(), rewritten); err != nil {
		t.Fatal(err)
	}
	f.judge(first, "Successful")
	if d, err := c.Reconcile(context.Background()); d.Kind != Verify || err != nil {
		t.Fatalf("with the object rewritten the reconcile decided %v, %v; want a new verification", d, err)
	}
	if f.st.Verified == 1 || f.st.Analysis.Evidence.Version != f.obj.GetResourceVersion() {
		t.Fatalf("the first run certified 20, or the new evidence is not of the version served: %+v", *f.st)
	}
	run(t, c, f, bound(1))
	if boundRun(t, c, f) == first {
		t.Fatalf("the new version is judged by the first run")
	}
}

// The run the operator creates is the promotion's analysis spec, with the labels the cell's
// admission requires, under a name that is a valid object name and that no other run of the
// promotion takes.
func TestAnalysisRunCarriesTheSpecAndLabels(t *testing.T) {
	c, f := analyzedCanary(t)
	c.Promotion.Labels = map[string]string{"runtime.getloopscale.com/environment-uid": "e1"}
	run(t, c, f, bound(1))
	r := f.runs[boundRun(t, c, f)]
	if r.GroupVersionKind() != AnalysisRun || r.GetNamespace() != "app" {
		t.Fatalf("the run is %s in %q", r.GroupVersionKind(), r.GetNamespace())
	}
	if got := r.GetLabels()["runtime.getloopscale.com/environment-uid"]; got != "e1" {
		t.Fatalf("the run has labels %v, want the promotion's", r.GetLabels())
	}
	spec, _, _ := unstructured.NestedMap(r.Object, "spec")
	if !equalJSON(spec, analysisSpec()) {
		t.Fatalf("the run's spec is %v, want %v", spec, analysisSpec())
	}
	names := map[string]bool{}
	for _, p := range []Promotion{{Namespace: "app", Name: "web"}, {Namespace: "app", Name: strings.Repeat("w", 253)}} {
		cc := &Canary{Promotion: p}
		for n := int64(1); n <= 3; n++ {
			name := cc.runName(n)
			if errs := validation.IsDNS1123Subdomain(name); len(errs) != 0 {
				t.Errorf("run name %q: %v", name, errs)
			}
			if names[name] {
				t.Errorf("two runs share the name %q", name)
			}
			names[name] = true
		}
	}
}

func equalJSON(a, b map[string]any) bool { return mustJSON(a) == mustJSON(b) }

func mustJSON(m map[string]any) string {
	b, err := (&unstructured.Unstructured{Object: m}).MarshalJSON()
	if err != nil {
		panic(err)
	}
	return string(b)
}

// The operator creates each AnalysisRun through the barrier, as an attempt of its leader
// generation, so that the cell's admission refuses one that lands once the environment closed
// (ApplyDesign.tla: SendAnalysis and StoreAnalysis under GAnalysisBarrier).
func TestAnalysisRunIsCreatedThroughTheBarrier(t *testing.T) {
	var managers []string
	cl := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			o := &client.CreateOptions{}
			o.ApplyOptions(opts)
			managers = append(managers, obj.GetObjectKind().GroupVersionKind().Kind+" "+o.FieldManager)
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	store := &barrier.Store{Client: cl, Namespace: "loop-runtime-system", Exempt: []string{"kube-system"}}
	ctx := context.Background()
	if err := store.Open(ctx, "env", 3, "app"); err != nil {
		t.Fatal(err)
	}
	c := &Canary{Writer: &barrier.Writer{Client: cl, Record: store, Environment: "env", Generation: 3},
		Promotion: Promotion{Namespace: "app", Name: "web", Analysis: analysisSpec()}}
	managers = nil
	r, err := c.newRun(7)
	if err != nil {
		t.Fatal(err)
	}
	if err := (live{c}).createRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	prefix := "AnalysisRun " + barrier.FieldManager(3, "")
	if len(managers) != 1 || !strings.HasPrefix(managers[0], prefix) {
		t.Fatalf("the run was created as %v, want one attempt of generation 3 (%s...)", managers, prefix)
	}
}

// The certification on a successful analysis reads the weighted object again: a write to it
// between the read the decision was taken on and the certification certifies nothing.
func TestCertificationOnAnAnalysisReadsTheObjectAgain(t *testing.T) {
	c, f := analyzedCanary(t)
	run(t, c, f, bound(1))
	f.judge(boundRun(t, c, f), "Successful")
	f.after["run"] = func() {
		if err := f.update(context.Background(), f.obj.DeepCopy()); err != nil {
			t.Fatal(err)
		}
	}
	before := *f.st
	if d, err := c.Reconcile(context.Background()); d.Kind != Certify || !errors.Is(err, ErrStaleEvidence) {
		t.Fatalf("with the object rewritten after the read the reconcile decided %v, %v; want stale evidence", d, err)
	}
	if *f.st != before {
		t.Fatalf("the certification across the rewrite changed the state: %+v, was %+v", *f.st, before)
	}
}

// A removal of a run decided on a read in which the run was not bound never deletes it once
// the binding landed: another run is asked for first, on condition of the state the decision
// was taken on, so the binding refuses it.
func TestRunRemovalNeverDeletesARunBoundAfterTheRead(t *testing.T) {
	a, f := analyzedCanary(t)
	run(t, a, f, func(s State) bool { return s.Analysis.Run != 0 })
	b := other(a)
	var bDecided Decision
	var bErr error
	f.after["createRun"] = func() {
		created := f.runs[a.runName(f.st.Analysis.Run)].GetUID()
		// b reads the state with the run not bound, then the run; then a's binding lands,
		// before b acts.
		f.after["run"] = func() {
			bound := f.st.RunBound(created)
			f.st = &bound
		}
		bDecided, bErr = b.Reconcile(context.Background())
	}
	_, _ = a.Reconcile(context.Background())
	if bDecided.Kind != RemoveRun {
		t.Fatalf("the second reconcile decided %v, want a removal decided before the binding", bDecided)
	}
	if f.st.Analysis.RunUID == "" || f.runs[a.runName(f.st.Analysis.Run)] == nil {
		t.Fatalf("the removal deleted the run bound after its read (%v): state %+v", bErr, *f.st)
	}
	if !errors.Is(bErr, ErrStateMoved) {
		t.Fatalf("the removal returned %v, want %v", bErr, ErrStateMoved)
	}
}
