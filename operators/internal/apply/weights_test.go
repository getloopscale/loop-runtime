// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/getloopscale/loop-runtime/operators/api/objectcontract"
)

func weightedService(entries ...map[string]any) *unstructured.Unstructured {
	list := make([]any, 0, len(entries))
	for _, e := range entries {
		list = append(list, e)
	}
	u := desiredObject(gvkTraefikSvcTest, map[string]any{"weighted": map[string]any{"services": list}}).Object
	return u
}

func entry(name string, port, weight int64) map[string]any {
	return map[string]any{"name": name, "port": port, "weight": weight}
}

// Codex on #1074: the read back accepted any two weights adding up to 100 (0/100 where the
// last safe step was 80/20), and never checked ports, namespaces or duplicates.
func TestRecoveredWeightsAreTheBootstrapOrTheStepWeight(t *testing.T) {
	desired := weightedService(entry("web-stable", 80, 100), entry("web-canary", 80, 0))
	cases := []struct {
		name string
		back *unstructured.Unstructured
		ok   bool
	}{
		{"bootstrap 100/0", weightedService(entry("web-stable", 80, 100), entry("web-canary", 80, 0)), true},
		{"the step's 80/20", weightedService(entry("web-stable", 80, 80), entry("web-canary", 80, 20)), true},
		{"all traffic to the canary", weightedService(entry("web-stable", 80, 0), entry("web-canary", 80, 100)), false},
		{"another weight", weightedService(entry("web-stable", 80, 50), entry("web-canary", 80, 50)), false},
		{"weights not adding up", weightedService(entry("web-stable", 80, 90), entry("web-canary", 80, 20)), false},
		{"another port", weightedService(entry("web-stable", 8080, 100), entry("web-canary", 80, 0)), false},
		{"a duplicate", weightedService(entry("web-stable", 80, 50), entry("web-stable", 80, 50)), false},
		{"another service", weightedService(entry("web-stable", 80, 100), entry("web-other", 80, 0)), false},
		{"one service only", weightedService(entry("web-stable", 80, 100)), false},
		{"another namespace", weightedService(map[string]any{"name": "web-stable", "port": int64(80), "weight": int64(100), "namespace": "other"}, entry("web-canary", 80, 0)), false},
	}
	for _, c := range cases {
		_, err := checkWeights(desired, c.back, "web-stable", "web-canary", 20)
		if c.ok && err != nil {
			t.Errorf("%s: refused: %v", c.name, err)
		}
		if !c.ok && !errors.Is(err, ErrRecoveryMismatch) {
			t.Errorf("%s: err = %v, want ErrRecoveryMismatch", c.name, err)
		}
	}
}

// canaryFixture is a canary at its 20% step, as Argo Rollouts leaves it: a Rollout whose
// status names the step and its weights, the weighted service at 80/20, two Services
// selecting their ReplicaSets, and one ready pod behind each.
type canaryFixture struct {
	// rolloutFields are the managed fields the Rollout reads with: the fake client keeps none.
	rolloutFields []metav1.ManagedFieldsEntry
	t             *testing.T
	a             *Applier
	c             client.Client
	w             WeightedRoute
	probe         struct{ err error }
}

var gvkRolloutTest = schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Rollout"}

func newCanaryFixture(t *testing.T) *canaryFixture {
	t.Helper()
	ctx := context.Background()
	f := &canaryFixture{t: t}
	rollout := child{gvk: gvkRolloutTest, name: "web", uid: "u-rollout", labelled: true, revision: "1"}.object()
	rollout.Object["spec"] = map[string]any{"strategy": map[string]any{"canary": map[string]any{"steps": []any{
		map[string]any{"setWeight": int64(20)}, map[string]any{"pause": map[string]any{}},
		map[string]any{"setWeight": int64(50)}, map[string]any{"pause": map[string]any{}},
	}}}}
	rollout.Object["status"] = map[string]any{"stableRS": "h1", "currentPodHash": "h2", "currentStepIndex": int64(1),
		"canary": map[string]any{"weights": statusOf(80, 20)}}
	ts := child{gvk: gvkTraefikSvcTest, name: "web", uid: "u-ts", labelled: true, revision: "1"}.object()
	ts.Object["spec"] = map[string]any{"weighted": map[string]any{"services": []any{entry("web-stable", 80, 80), entry("web-canary", 80, 20)}}}
	// The fake client assigns no UID on CREATE; the API server does.
	created := 0
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if obj.GetObjectKind().GroupVersionKind().Kind == "Rollout" && f.rolloutFields != nil {
				obj.SetManagedFields(f.rolloutFields)
			}
			return nil
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetUID() == "" {
				created++
				obj.SetUID(types.UID(fmt.Sprintf("u-created-%d", created)))
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	f.a, f.c = pruneFixtureWith(t, c, nil, []*Record{
		record(gvkRolloutTest, "rollouts", "web", "u-rollout", 1), record(gvkTraefikSvcTest, "traefikservices", "web", "u-ts", 1),
		record(gvkServiceTest, "services", "web-stable", "u-stable", 1), record(gvkServiceTest, "services", "web-canary", "u-canary", 1),
	})
	objs := []client.Object{rollout, ts}
	yes := true
	for _, b := range []struct{ svc, uid, hash string }{{"web-stable", "u-stable", "h1"}, {"web-canary", "u-canary", "h2"}} {
		svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "env", Name: b.svc, UID: types.UID(b.uid),
			Labels: map[string]string{LabelOwnerUID: testOwner, LabelRevision: "1"}},
			Spec: corev1.ServiceSpec{Selector: map[string]string{"rollouts-pod-template-hash": b.hash},
				Ports: []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(5678)}}}}
		rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: "env", Name: "web-" + b.hash, UID: types.UID("u-rs-" + b.hash),
			Labels:          map[string]string{"rollouts-pod-template-hash": b.hash},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "argoproj.io/v1alpha1", Kind: "Rollout", Name: "web", UID: "u-rollout", Controller: &yes}}}}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "env", Name: "web-" + b.hash + "-a", UID: types.UID("u-pod-" + b.hash),
			Labels:          map[string]string{"rollouts-pod-template-hash": b.hash},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: &yes}}}}
		slice := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: "env", Name: b.svc + "-x",
			Labels: map[string]string{discoveryv1.LabelServiceName: b.svc}},
			AddressType: discoveryv1.AddressTypeIPv4,
			Ports:       []discoveryv1.EndpointPort{{Port: ptr.To[int32](5678)}},
			Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.1"}, Conditions: discoveryv1.EndpointConditions{Ready: &yes},
				TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: "env", Name: pod.Name, UID: pod.UID}}}}
		objs = append(objs, svc, rs, pod, slice)
	}
	for _, o := range objs {
		if err := f.c.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	f.w = WeightedRoute{
		Rollout: RefOf(rollout),
		Weighted: Desired{Object: weightedService(entry("web-stable", 80, 100), entry("web-canary", 80, 0)),
			Modalities: []objectcontract.Modality{objectcontract.DeliveryCanary}},
		StableRoute: desiredObject(schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "IngressRoute"},
			map[string]any{"routes": []any{map[string]any{"match": "Host(`web`)", "kind": "Rule",
				"services": []any{map[string]any{"name": "web-stable", "port": int64(80)}}}}}),
		StableService: "web-stable", CanaryService: "web-canary",
		Probe: func(context.Context, map[string]int64) error { return f.probe.err },
	}
	f.w.StableRoute.Object.SetName("web-stable")
	f.w.Weighted.Object.SetNamespace("env")
	f.w.Weighted.Object.SetName("web")
	return f
}

func statusOf(stable, canary int64) map[string]any {
	return map[string]any{
		"stable": map[string]any{"weight": stable, "serviceName": "web-stable", "podTemplateHash": "h1"},
		"canary": map[string]any{"weight": canary, "serviceName": "web-canary", "podTemplateHash": "h2"},
	}
}

// edit reads an object, changes it and writes it back.
func (f *canaryFixture) edit(o client.Object, change func()) {
	f.t.Helper()
	if err := f.c.Get(context.Background(), client.ObjectKeyFromObject(o), o); err != nil {
		f.t.Fatal(err)
	}
	change()
	if err := f.c.Update(context.Background(), o); err != nil {
		f.t.Fatal(err)
	}
}

func (f *canaryFixture) unstructured(gvk schema.GroupVersionKind, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace("env")
	u.SetName(name)
	return u
}

func (f *canaryFixture) setWeights(stable, canary int64) {
	ts := f.unstructured(gvkTraefikSvcTest, "web")
	f.edit(ts, func() {
		ts.Object["spec"] = map[string]any{"weighted": map[string]any{"services": []any{entry("web-stable", 80, stable), entry("web-canary", 80, canary)}}}
	})
}

func (f *canaryFixture) setStatus(index, stable, canary int64) {
	r := f.unstructured(gvkRolloutTest, "web")
	f.edit(r, func() {
		_ = unstructured.SetNestedField(r.Object, index, "status", "currentStepIndex")
		_ = unstructured.SetNestedMap(r.Object, statusOf(stable, canary), "status", "canary", "weights")
	})
}

func (f *canaryFixture) safe() SafeDistribution {
	f.t.Helper()
	d, err := f.a.safeDistribution(context.Background(), RefOf(f.w.Weighted.Object))
	if err != nil {
		f.t.Fatal(err)
	}
	return d
}

func (f *canaryFixture) observe(want bool) string {
	f.t.Helper()
	proven, why, err := f.a.ObserveWeights(context.Background(), f.w)
	if err != nil || proven != want {
		f.t.Fatalf("proven=%v (%s) err=%v, want %v", proven, why, err, want)
	}
	return why
}

// Codex on #1074, third review: a distribution became the safe one on the weighted service
// and the step alone. Now the desired step is kept apart, and a distribution is proven only
// when the Rollout's status weights, the weighted service, the identities, the destinations
// and the traffic measured agree.
func TestOnlyADistributionEveryWitnessAgreesOnIsSafe(t *testing.T) {
	ctx := context.Background()
	f := newCanaryFixture(t)
	f.observe(true)
	if d := f.safe(); d.Weights["web-canary"] != 20 || d.StableHash != "h1" || d.CanaryHash != "h2" || d.StepIndex != 1 || d.WeightedUID != "u-ts" {
		t.Fatalf("recorded %+v", d)
	}

	// Argo Rollouts wrote the next step's weight and its status update is held: the step the
	// Rollout asks for is recorded, the safe distribution is not replaced.
	f.setStatus(2, 80, 20)
	f.setWeights(50, 50)
	why := f.observe(false)
	t.Logf("torn: %s", why)
	raw, ok, err := f.a.Journal.Value(ctx, desiredKey(RefOf(f.w.Weighted.Object)))
	if err != nil || !ok || !strings.Contains(raw, `"stepIndex":2`) || !strings.Contains(raw, `"canaryWeight":50`) {
		t.Errorf("desired step %q (%v, %v), want step 2 at 50", raw, ok, err)
	}
	if d := f.safe(); d.Weights["web-canary"] != 20 || d.StepIndex != 1 {
		t.Errorf("a torn distribution replaced the safe one: %+v", d)
	}

	// The weighted service and the step agree, the Rollout's status does not.
	f.setStatus(1, 50, 50)
	f.setWeights(80, 20)
	if why := f.observe(false); !strings.Contains(why, "status") {
		t.Errorf("status weights disagree: %s", why)
	}
	f.setStatus(1, 80, 20)
	f.observe(true)

	// Traffic does not match.
	f.probe.err = errors.New("canary share 0.5")
	if why := f.observe(false); !strings.Contains(why, "traffic") {
		t.Errorf("probe failed: %s", why)
	}
	f.probe.err = nil

	// An endpoint names a pod that was deleted and created again under the same name.
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "env", Name: "web-h2-a"}}
	if err := f.c.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Delete(ctx, pod); err != nil {
		t.Fatal(err)
	}
	pod.UID, pod.ResourceVersion = "u-pod-h2-again", ""
	if err := f.c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if why := f.observe(false); !strings.Contains(why, "UID") {
		t.Errorf("stale endpoint: %s", why)
	}
}

// Codex on #1074, third review: a recovery that recreated the weighted service went on with
// its later steps after the object disappeared again. Every step after the recreation now
// holds only while the recreated object lives; when it is gone, the recovery recreates it.
func TestARecoveryWhoseObjectVanishesAgainRecreatesIt(t *testing.T) {
	ctx := context.Background()
	f := newCanaryFixture(t)
	f.observe(true)
	ref := RefOf(f.w.Weighted.Object)
	if err := f.c.Delete(ctx, f.unstructured(gvkTraefikSvcTest, "web")); err != nil {
		t.Fatal(err)
	}
	st := &recoveryState{Step: StepWeightsVerified, Safe: f.safe(), Recreated: "u-recreated-then-lost"}
	if err := f.a.saveRecovery(ctx, recoveryKey(ref), st); err != nil {
		t.Fatal(err)
	}
	f.probe.err = errors.New("stop here")
	steps, err := f.a.RecoverWeightedService(ctx, f.w)
	if !slices.Contains(steps, StepRecreated) {
		t.Fatalf("steps %v err %v, want the weighted service recreated", steps, err)
	}
	got, err := f.a.loadRecovery(ctx, recoveryKey(ref))
	if err != nil || got == nil || got.Recreated == "" || got.Recreated == "u-recreated-then-lost" {
		t.Errorf("recovery %+v (%v), want the new object's UID recorded", got, err)
	}
}

// Codex on #1074, third review: the recovery ended when it resumed the Rollout. It now stays
// open until a distribution is proven again on the recreated weighted service.
func TestARecoveryStaysOpenUntilTheDistributionIsProvenAgain(t *testing.T) {
	ctx := context.Background()
	f := newCanaryFixture(t)
	f.observe(true)
	ref := RefOf(f.w.Weighted.Object)
	if err := f.c.Delete(ctx, f.unstructured(gvkTraefikSvcTest, "web")); err != nil {
		t.Fatal(err)
	}
	steps, err := f.a.RecoverWeightedService(ctx, f.w)
	if !errors.Is(err, ErrAwaitingReturn) || len(steps) == 0 || steps[len(steps)-1] != StepResumed {
		t.Fatalf("steps %v err %v, want resumed and awaiting the return", steps, err)
	}
	if st, _ := f.a.loadRecovery(ctx, recoveryKey(ref)); st == nil {
		t.Fatal("the recovery was closed before the distribution was proven again")
	}
	// Argo Rollouts writes the step back on the recreated object.
	f.setWeights(80, 20)
	steps, err = f.a.RecoverWeightedService(ctx, f.w)
	if err != nil || !slices.Equal(steps, []RecoveryStep{StepReturned}) {
		t.Fatalf("steps %v err %v, want the return proven", steps, err)
	}
	if st, _ := f.a.loadRecovery(ctx, recoveryKey(ref)); st != nil {
		t.Errorf("recovery %+v still open", st)
	}
	if d := f.safe(); d.WeightedUID == "u-ts" || d.Weights["web-canary"] != 20 {
		t.Errorf("safe %+v, want the 20%% step on the recreated object", d)
	}
}

// Found while sweeping #1074 for partial failures: someone pauses the Rollout while a
// recovery runs, between its pause and its resume. The resume used to remove that pause.
// The recovery resumes only a pause it alone holds; another holder's pause stays, and the
// recovery waits for the return like it does for a Rollout paused before the loss.
func TestARecoveryKeepsAPauseSomeoneElseSet(t *testing.T) {
	ctx := context.Background()
	f := newCanaryFixture(t)
	f.observe(true)
	if err := f.c.Delete(ctx, f.unstructured(gvkTraefikSvcTest, "web")); err != nil {
		t.Fatal(err)
	}
	f.probe.err = errors.New("stop before resuming")
	if _, err := f.a.RecoverWeightedService(ctx, f.w); err == nil {
		t.Fatal("the recovery went on past a failing probe")
	}
	// The Rollout is paused by the recovery; someone else now holds the pause too.
	f.rolloutFields = []metav1.ManagedFieldsEntry{{Manager: "kubectl-argo-rollouts", Operation: metav1.ManagedFieldsOperationUpdate,
		APIVersion: "argoproj.io/v1alpha1", FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:paused":{}}}`)}}}
	f.probe.err = nil
	steps, err := f.a.RecoverWeightedService(ctx, f.w)
	if !errors.Is(err, ErrAwaitingReturn) || !slices.Contains(steps, StepResumed) {
		t.Fatalf("steps %v err %v, want resumed (as far as it may) and awaiting the return", steps, err)
	}
	r := f.unstructured(gvkRolloutTest, "web")
	if err := f.c.Get(ctx, client.ObjectKeyFromObject(r), r); err != nil {
		t.Fatal(err)
	}
	if paused, _, _ := unstructured.NestedBool(r.Object, "spec", "paused"); !paused {
		t.Error("the recovery removed a pause someone else holds")
	}
}
