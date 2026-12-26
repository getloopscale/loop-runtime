// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package canary

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
)

// fakeCluster is the cluster Reconcile talks to, in memory: the weighted object, the state in
// the barrier record, the identity of the promotion's objects, and the weights every router
// serves. after runs a hook once, right after the call it names returned, so a test can put
// another process's work, or someone's deletion, between two calls of a reconcile.
type fakeCluster struct {
	t        *testing.T
	obj      *unstructured.Unstructured
	nextUID  int
	rv       int
	st       *State
	id       Identity
	served   map[string]int64
	after    map[string]func()
	failNext map[string]error
	writes   []string
	// runs are the AnalysisRuns, by name.
	runs map[string]*unstructured.Unstructured
}

func newFakeCluster(t *testing.T) *fakeCluster {
	return &fakeCluster{t: t, id: Identity{ConfirmedService: "svc-1", CandidateService: "svc-2", Templates: "t", Destinations: "d", Rule: "r"},
		after: map[string]func(){}, failNext: map[string]error{}, runs: map[string]*unstructured.Unstructured{}}
}

func (f *fakeCluster) called(name string) error {
	if err, ok := f.failNext[name]; ok {
		delete(f.failNext, name)
		return err
	}
	return nil
}

func (f *fakeCluster) hook(name string) {
	if h, ok := f.after[name]; ok {
		delete(f.after, name)
		h()
	}
}

func (f *fakeCluster) weighted(context.Context) (*unstructured.Unstructured, error) {
	defer f.hook("weighted")
	if f.obj == nil {
		return nil, nil
	}
	return f.obj.DeepCopy(), nil
}

func (f *fakeCluster) state(context.Context) (State, bool, error) {
	defer f.hook("state")
	if f.st == nil {
		return State{}, false, nil
	}
	return *f.st, true, nil
}

func (f *fakeCluster) change(_ context.Context, compute func(State, bool) (State, error)) error {
	defer f.hook("change")
	if err := f.called("change"); err != nil {
		return err
	}
	var cur State
	if f.st != nil {
		cur = *f.st
	}
	n, err := compute(cur, f.st != nil)
	if err != nil {
		return err
	}
	f.st = &n
	f.writes = append(f.writes, "change")
	return nil
}

func (f *fakeCluster) create(_ context.Context, obj *unstructured.Unstructured) error {
	defer f.hook("create")
	if f.obj != nil {
		return fmt.Errorf("already exists")
	}
	f.nextUID++
	f.rv++
	obj.SetUID(types.UID("uid-" + strconv.Itoa(f.nextUID)))
	obj.SetResourceVersion(strconv.Itoa(f.rv))
	f.obj = obj.DeepCopy()
	f.writes = append(f.writes, "create")
	return f.called("create")
}

func (f *fakeCluster) update(_ context.Context, obj *unstructured.Unstructured) error {
	defer f.hook("update")
	if f.obj == nil || f.obj.GetUID() != obj.GetUID() || f.obj.GetResourceVersion() != obj.GetResourceVersion() {
		return fmt.Errorf("conflict")
	}
	f.rv++
	f.obj = obj.DeepCopy()
	f.obj.SetResourceVersion(strconv.Itoa(f.rv))
	f.writes = append(f.writes, "update")
	return nil
}

func (f *fakeCluster) remove(_ context.Context, obj *unstructured.Unstructured) error {
	defer f.hook("remove")
	if f.obj == nil || f.obj.GetUID() != obj.GetUID() || f.obj.GetResourceVersion() != obj.GetResourceVersion() {
		return fmt.Errorf("precondition failed")
	}
	f.obj = nil
	f.writes = append(f.writes, "remove")
	return nil
}

func (f *fakeCluster) serves(_ context.Context, weights map[string]int64) error {
	defer f.hook("serves")
	if !maps.Equal(f.served, weights) {
		return fmt.Errorf("serves %v", f.served)
	}
	return nil
}

func (f *fakeCluster) identity(context.Context) (Identity, error) {
	defer f.hook("identity")
	return f.id, nil
}

func (f *fakeCluster) run(_ context.Context, name string) (*unstructured.Unstructured, error) {
	defer f.hook("run")
	if r, ok := f.runs[name]; ok {
		return r.DeepCopy(), nil
	}
	return nil, nil
}

func (f *fakeCluster) createRun(_ context.Context, obj *unstructured.Unstructured) error {
	defer f.hook("createRun")
	if _, ok := f.runs[obj.GetName()]; ok {
		return fmt.Errorf("already exists")
	}
	f.nextUID++
	f.rv++
	obj.SetUID(types.UID("run-uid-" + strconv.Itoa(f.nextUID)))
	obj.SetResourceVersion(strconv.Itoa(f.rv))
	f.runs[obj.GetName()] = obj.DeepCopy()
	f.writes = append(f.writes, "createRun")
	return f.called("createRun")
}

func (f *fakeCluster) removeRun(_ context.Context, obj *unstructured.Unstructured) error {
	defer f.hook("removeRun")
	r, ok := f.runs[obj.GetName()]
	if !ok || r.GetUID() != obj.GetUID() || r.GetResourceVersion() != obj.GetResourceVersion() {
		return fmt.Errorf("precondition failed")
	}
	delete(f.runs, obj.GetName())
	f.writes = append(f.writes, "removeRun")
	return nil
}

// judge writes phase as the result of the AnalysisRun name, as the Argo analysis controller
// does.
func (f *fakeCluster) judge(name, phase string) {
	f.t.Helper()
	r, ok := f.runs[name]
	if !ok {
		f.t.Fatalf("no AnalysisRun %s to judge", name)
	}
	f.rv++
	r.Object["status"] = map[string]any{"phase": phase}
	r.SetResourceVersion(strconv.Itoa(f.rv))
}

// deleteObject deletes the weighted object from outside the operator.
func (f *fakeCluster) deleteObject() { f.obj = nil }

// propagate lets every router install what the object publishes.
func (f *fakeCluster) propagate(c *Canary) {
	f.served = nil
	if f.obj != nil {
		if step := c.stepOf(f.obj, f.st.Generation); step >= 0 {
			f.served = c.Promotion.Weights(step, f.st.Generation)
		}
	}
}

// other is a second process driving the same promotion on the same cluster.
func other(c *Canary) *Canary { return &Canary{Promotion: c.Promotion, cluster: c.cluster} }

func fakeCanary(t *testing.T) (*Canary, *fakeCluster) {
	f := newFakeCluster(t)
	c := &Canary{Promotion: Promotion{Namespace: "app", Name: "web", Confirmed: "srv-r1", Candidate: "srv-r2", Port: 80, Steps: testSteps}, cluster: f}
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return c, f
}

// run reconciles, letting the routers install each write, until stop holds.
func run(t *testing.T, c *Canary, f *fakeCluster, stop func(State) bool) {
	t.Helper()
	for i := 0; i < 40; i++ {
		if stop(*f.st) {
			return
		}
		if _, err := c.Reconcile(context.Background()); err != nil && !errors.Is(err, ErrNotServed) {
			t.Fatalf("reconcile: %v", err)
		}
		f.propagate(c)
	}
	t.Fatalf("no stop after 40 reconciles: %+v", *f.st)
}

func certified(step int) func(State) bool {
	return func(s State) bool {
		return s.Phase == PhaseProgress && s.Verified == step && s.VerifiedGeneration == s.Generation
	}
}

// A verification that read the routers before another reconcile went further never lands
// over the later state: the routers served 0, but by the time the certification is written
// the other reconcile certified 0, resumed, published and certified 20. Writing 0 over it
// would freeze 0 at the next loss.
func TestLateVerificationNeverOverwritesALaterCertification(t *testing.T) {
	c, f := fakeCanary(t)
	run(t, c, f, func(s State) bool { return s.WeightedUID != "" })
	f.propagate(c)
	f.after["serves"] = func() {
		run(t, other(c), f, certified(1))
	}
	_, err := c.Reconcile(context.Background())
	if !errors.Is(err, ErrStateMoved) {
		t.Fatalf("the late verification of 0 returned %v, want %v", err, ErrStateMoved)
	}
	if s := *f.st; s.Verified != 1 || s.VerifiedGeneration != s.Generation {
		t.Fatalf("after the late verification the state is %+v, want 20 still certified", s)
	}
}

// A reconcile that read the state before another one created, bound and published 20 on the
// object never deletes it: what it read of the object and of the state is one moment's.
func TestReconcileNeverRemovesAnObjectBoundMeanwhile(t *testing.T) {
	c, f := fakeCanary(t)
	f.after["state"] = func() {
		b := other(c)
		run(t, b, f, certified(0))
		if d, err := b.Reconcile(context.Background()); d.Kind != Publish || err != nil {
			t.Fatalf("the other reconcile decided %v, %v; want to publish 20", d, err)
		}
	}
	d, err := c.Reconcile(context.Background())
	if f.obj == nil || f.st.WeightedUID != f.obj.GetUID() {
		t.Fatalf("the reconcile decided %v (%v) and removed the object the state binds: %+v", d, err, *f.st)
	}
	if !errors.Is(err, ErrRaced) {
		t.Fatalf("the reconcile that read across the other one's writes returned %v, %v; want %v", d, err, ErrRaced)
	}
}

// An object left by a crash between its creation and its binding is never bound: the next
// reconcile removes it and creates the generation's own.
func TestObjectCreatedButNotBoundIsRemoved(t *testing.T) {
	c, f := fakeCanary(t)
	f.after["create"] = func() { f.failNext["change"] = errors.New("the operator stops") }
	if d, err := c.Reconcile(context.Background()); d.Kind != Create || err == nil {
		t.Fatalf("the first reconcile decided %v, %v; want a creation whose binding fails", d, err)
	}
	orphan := f.obj.GetUID()
	if d, err := c.Reconcile(context.Background()); d.Kind != Remove || err != nil || f.obj != nil {
		t.Fatalf("on the orphan the reconcile decided %v, %v; want to remove it", d, err)
	}
	if d, err := c.Reconcile(context.Background()); d.Kind != Create || err != nil || f.st.WeightedUID == orphan || f.st.WeightedUID != f.obj.GetUID() {
		t.Fatalf("after the removal the reconcile decided %v, %v with state %+v; want a new object bound", d, err, *f.st)
	}
}

// The evidence of a verification is of the object it read: if the object is deleted and
// recreated with the same weights while the routers are read, nothing is certified.
func TestVerificationOfAReplacedObjectCertifiesNothing(t *testing.T) {
	c, f := fakeCanary(t)
	run(t, c, f, func(s State) bool { return s.WeightedUID != "" })
	f.propagate(c)
	f.after["serves"] = func() {
		same := f.obj.DeepCopy()
		f.deleteObject()
		if err := f.create(context.Background(), same); err != nil {
			t.Fatal(err)
		}
	}
	before := *f.st
	_, err := c.Reconcile(context.Background())
	if !errors.Is(err, ErrStaleEvidence) && !errors.Is(err, ErrRaced) {
		t.Fatalf("the verification across the replacement returned %v, want stale evidence", err)
	}
	if *f.st != before {
		t.Fatalf("the verification across the replacement changed the state: %+v, was %+v", *f.st, before)
	}
}

// The promotion holds only while its objects are the ones it started with: a Service or a
// workload recreated under the same name, a workload running another pod template, a Service
// sending traffic elsewhere, or another route rule, stops it before any write.
func TestChangedIdentityStopsThePromotion(t *testing.T) {
	for _, change := range []func(*Identity){
		func(id *Identity) { id.CandidateService = "svc-2b" },
		func(id *Identity) { id.ConfirmedWorkload = "w-1b" },
		func(id *Identity) { id.Destinations = "elsewhere" },
		func(id *Identity) { id.Templates = "another version" },
		func(id *Identity) { id.Rule = "another" },
	} {
		c, f := fakeCanary(t)
		run(t, c, f, certified(1))
		change(&f.id)
		f.deleteObject()
		writes, before := len(f.writes), *f.st
		if _, err := c.Reconcile(context.Background()); !errors.Is(err, ErrIdentityChanged) {
			t.Errorf("with identity %+v the reconcile returned %v, want %v", f.id, err, ErrIdentityChanged)
		}
		if len(f.writes) != writes || *f.st != before {
			t.Errorf("with identity %+v the reconcile wrote %v", f.id, f.writes[writes:])
		}
	}
}

// The state's key is a valid key of the ConfigMap that holds the barrier record, for any
// namespace and name Kubernetes accepts, and two promotions never share one.
func TestStateKeyIsAConfigMapKey(t *testing.T) {
	long := strings.Repeat("n", 50)
	longer := strings.Repeat("a", 203)
	keys := map[string]bool{}
	for _, p := range []Promotion{
		{Namespace: "canary-8287fb9e", Name: "web"},
		{Namespace: long, Name: longer},
		{Namespace: long, Name: longer[:202] + "b"},
	} {
		c := &Canary{Promotion: p}
		if errs := validation.IsConfigMapKey(c.key()); len(errs) != 0 {
			t.Errorf("key %q is not a ConfigMap key: %v", c.key(), errs)
		}
		if keys[c.key()] {
			t.Errorf("two promotions share key %q", c.key())
		}
		keys[c.key()] = true
	}
}

// A removal decided on a snapshot in which the object was not bound never deletes it once
// the binding landed: the removal is recorded first, on condition of the state the decision
// was taken on, so the binding refuses it.
func TestRemovalNeverDeletesAnObjectBoundAfterTheSnapshot(t *testing.T) {
	a, f := fakeCanary(t)
	b := other(a)
	var bErr error
	var bDecided Decision
	f.after["create"] = func() {
		created := f.obj.GetUID()
		// b reads the object, the state with the creation recorded and not bound, and the
		// object again; then a's binding lands, before b acts.
		f.after["weighted"] = func() {
			f.after["weighted"] = func() {
				bound := f.st.Bound(created)
				f.st = &bound
			}
		}
		bDecided, bErr = b.Reconcile(context.Background())
	}
	_, _ = a.Reconcile(context.Background())
	if bDecided.Kind != Remove {
		t.Fatalf("the second reconcile decided %v, want a removal decided before the binding", bDecided)
	}
	if f.obj == nil || f.st.WeightedUID != f.obj.GetUID() {
		t.Fatalf("the removal deleted the object bound after its snapshot (%v): state %+v", bErr, *f.st)
	}
	if !errors.Is(bErr, ErrStateMoved) {
		t.Fatalf("the removal returned %v, want %v", bErr, ErrStateMoved)
	}
}

// The weighted object carries the promotion's labels, the identity of the tenant, project and
// environment the cell's admission requires on every TraefikService the operator writes.
func TestCreatedObjectCarriesThePromotionLabels(t *testing.T) {
	c, f := fakeCanary(t)
	c.Promotion.Labels = map[string]string{"runtime.getloopscale.com/environment-uid": "e1"}
	if d, err := c.Reconcile(context.Background()); d.Kind != Create || err != nil {
		t.Fatalf("the first reconcile decided %v, %v; want to create the object", d, err)
	}
	if got := f.obj.GetLabels()["runtime.getloopscale.com/environment-uid"]; got != "e1" {
		t.Fatalf("the created object has labels %v, want the promotion's", f.obj.GetLabels())
	}
}

// The recovery publishes the frozen step only once every router serves the recreated object
// at step 0: the stable distribution is proven on the new object before it moves.
func TestRecoveryProvesTheRecreatedObjectBeforeRepublishing(t *testing.T) {
	c, f := fakeCanary(t)
	run(t, c, f, certified(1))
	f.deleteObject()
	f.served = nil
	ctx := context.Background()
	for _, want := range []Kind{RecordLoss, Create} {
		if d, err := c.Reconcile(ctx); d.Kind != want || err != nil {
			t.Fatalf("the recovery decided %v, %v; want %s", d, err, want)
		}
	}
	version := f.obj.GetResourceVersion()
	if d, err := c.Reconcile(ctx); d.Kind != Publish || !errors.Is(err, ErrNotServed) || f.obj.GetResourceVersion() != version {
		t.Fatalf("with no router serving the recreated object the recovery decided %v, %v and wrote it; want to wait", d, err)
	}
	f.propagate(c)
	if d, err := c.Reconcile(ctx); d.Kind != Publish || d.Step != 1 || err != nil {
		t.Fatalf("with the recreated object served the recovery decided %v, %v; want to publish 20", d, err)
	}
}

// A certified step whose route the routers no longer serve does not move: the next step goes
// out only while the routers still serve the step it follows.
func TestStepThatStoppedBeingServedDoesNotAdvance(t *testing.T) {
	c, f := fakeCanary(t)
	run(t, c, f, certified(1))
	f.served = nil
	version := f.obj.GetResourceVersion()
	if d, err := c.Reconcile(context.Background()); d.Kind != Publish || !errors.Is(err, ErrNotServed) || f.obj.GetResourceVersion() != version {
		t.Fatalf("with step 20 no longer served the promotion decided %v, %v and wrote the object; want to wait", d, err)
	}
}
