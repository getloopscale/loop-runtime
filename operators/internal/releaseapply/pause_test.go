// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/health"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// stubScale is a scale chain that certifies what scalebounds.Chain would on the cluster's
// objects as envtest holds them, where neither KEDA nor the guard runs: a pause only once the
// Deployment's scale is zero, and a floor only once the Deployment is at the ScaledObject's
// floor or above. guard stands for what the chain checks beyond those objects (the guard
// answers for the namespace, KEDA reports Paused=True): while it is false, neither is
// certified. A certification ends with the chain's own certifying write (scalebounds.Fence),
// which the health read after it sees. It counts its calls.
type stubScale struct {
	mu             sync.Mutex
	guard          bool
	pauses, floors int
}

func (s *stubScale) setGuard(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.guard = on
}

func (s *stubScale) calls() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pauses, s.floors
}

func (s *stubScale) CertifyPause(ctx context.Context, w *barrier.Writer, namespace, deployment string) error {
	s.mu.Lock()
	s.pauses++
	guard := s.guard
	s.mu.Unlock()
	notYet := func(format string, args ...any) error {
		return &scalebounds.NotCertifiedError{Namespace: namespace, Target: deployment, Reason: fmt.Sprintf(format, args...)}
	}
	dep := &appsv1.Deployment{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: namespace, Name: deployment}, dep); err != nil {
		return err
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0 {
		return notYet("deployment %s has %v replicas", deployment, dep.Spec.Replicas)
	}
	if !guard {
		return notYet("KEDA does not report ScaledObject %s Paused=True", scalebounds.ScaledObjectName(deployment))
	}
	return scalebounds.Fence(ctx, w, dep, "pause", scalebounds.PauseFenceLabel, dep.ResourceVersion)
}

func (s *stubScale) CertifyFloor(ctx context.Context, w *barrier.Writer, namespace, deployment string) (int32, error) {
	s.mu.Lock()
	s.floors++
	guard := s.guard
	s.mu.Unlock()
	notYet := func(format string, args ...any) error {
		return &scalebounds.NotCertifiedError{Namespace: namespace, Target: deployment, What: "floor", Reason: fmt.Sprintf(format, args...)}
	}
	so := &unstructured.Unstructured{}
	so.SetGroupVersionKind(scalebounds.ScaledObjectGVK)
	if err := admin.Get(ctx, client.ObjectKey{Namespace: namespace, Name: scalebounds.ScaledObjectName(deployment)}, so); err != nil {
		return 0, err
	}
	floor, _, _ := unstructured.NestedInt64(so.Object, "spec", "minReplicaCount")
	dep := &appsv1.Deployment{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: namespace, Name: deployment}, dep); err != nil {
		return 0, err
	}
	if dep.Spec.Replicas == nil || int64(*dep.Spec.Replicas) < floor {
		return 0, notYet("deployment %s has %v replicas", deployment, dep.Spec.Replicas)
	}
	if !guard {
		return 0, notYet("the guard does not answer for deployment %s yet", deployment)
	}
	if err := scalebounds.Fence(ctx, w, dep, "floor", scalebounds.FloorFenceLabel, scalebounds.FloorFenceValue(int32(floor), dep.ResourceVersion)); err != nil {
		return 0, err
	}
	return int32(floor), nil
}

// CreateRoot is the chain's own: it writes nothing beyond the Deployment and the ScaledObject.
func (s *stubScale) CreateRoot(ctx context.Context, w *barrier.Writer, dep *appsv1.Deployment, so *unstructured.Unstructured, paused bool) error {
	return releaseapply.ChainCertifier{Reader: admin}.CreateRoot(ctx, w, dep, so, paused)
}

var _ releaseapply.ScaleCertifier = (*stubScale)(nil)

// scaledServer is the server of componentSnapshot scaled by its canonical ScaledObject between
// one and one replica, as the operator's render emits every workload: the Deployment carries no
// replicas. When paused, the ScaledObject carries the paused count of zero and the route leads
// to the platform's paused Service.
func scaledServer(t *testing.T, namespace string, paused bool) []byte {
	t.Helper()
	snap, err := celldelivery.ParseSnapshot(componentSnapshot(t, namespace, true))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range snap.Objects {
		switch o.Manifest["kind"] {
		case "Deployment":
			unstructured.RemoveNestedField(o.Manifest, "spec", "replicas")
		case "IngressRoute":
			if paused {
				routes, _, _ := unstructured.NestedSlice(o.Manifest, "spec", "routes")
				for i := range routes {
					routes[i].(map[string]any)["services"] = []any{map[string]any{"name": cellapi.PausedServiceName, "port": int64(cellapi.PausedServicePort)}}
				}
				if err := unstructured.SetNestedSlice(o.Manifest, routes, "spec", "routes"); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	pauseRoots(snap, paused)
	metadata := map[string]any{"name": "app-scaledobject", "namespace": namespace}
	if paused {
		metadata["annotations"] = map[string]any{cellapi.PausedReplicasAnnotation: cellapi.PausedReplicas}
	}
	snap.Objects = append(snap.Objects, celldelivery.SnapshotObject{Root: "app-workload", Manifest: map[string]any{
		"apiVersion": "keda.sh/v1alpha1", "kind": "ScaledObject", "metadata": metadata,
		"spec": map[string]any{"scaleTargetRef": map[string]any{"name": "app"}, "minReplicaCount": int64(1), "maxReplicaCount": int64(1),
			"triggers": []any{map[string]any{"type": "cpu", "metricType": "Utilization", "metadata": map[string]any{"value": "70"}}}},
	}})
	// The order the snapshot keeps: objects by root, apiVersion, kind and name.
	key := func(o celldelivery.SnapshotObject) string {
		name, _, _ := unstructured.NestedString(o.Manifest, "metadata", "name")
		return strings.Join([]string{o.Root, o.Manifest["apiVersion"].(string), o.Manifest["kind"].(string), name}, "\x00")
	}
	slices.SortFunc(snap.Objects, func(a, b celldelivery.SnapshotObject) int { return strings.Compare(key(a), key(b)) })
	b, err := celldelivery.EncodeSnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := celldelivery.ParseSnapshot(b); err != nil {
		t.Fatalf("the fixture's snapshot: %v", err)
	}
	return b
}

// pauseRoots delivers every workload of snap directly because of the pause, as the API renders
// a paused revision, when paused.
func pauseRoots(snap celldelivery.Snapshot, paused bool) {
	if !paused {
		return
	}
	for i := range snap.Roots {
		if snap.Roots[i].Unit == loopruntimev1.OwnershipUnitWorkload {
			snap.Roots[i].Delivery, snap.Roots[i].DirectReason = celldelivery.DeliveryDirect, celldelivery.DirectPaused
		}
	}
}

// scaleTo writes the Deployment's scale as KEDA does, through /scale.
func scaleTo(t *testing.T, namespace, name string, replicas int32) {
	t.Helper()
	ctx := context.Background()
	dep := deploymentOf(t, namespace, name)
	scale := &autoscalingv1.Scale{}
	if err := admin.SubResource("scale").Get(ctx, dep, scale); err != nil {
		t.Fatal(err)
	}
	scale.Spec.Replicas = replicas
	if err := admin.SubResource("scale").Update(ctx, dep, client.WithSubResourceBody(scale), client.FieldOwner("keda-operator")); err != nil {
		t.Fatal(err)
	}
}

// pausedFixture is a release of the paused server, applied by a reconciler whose applier
// certifies through scale.
func pausedFixture(t *testing.T, scale releaseapply.ScaleCertifier, paused bool) *componentFixture {
	t.Helper()
	f := componentOf(t, func(ns string) []byte { return scaledServer(t, ns, paused) }, proves())
	f.applier.Scale = scale
	return f
}

// A component its revision pauses is Paused only once the scale chain certified the pause
// (scalebounds.Chain.CertifyPause): its root is created paused at zero
// (scalebounds.Chain.CreateRoot), and while the chain does not certify, it is Progressing and the release is not Ready. Once certified, with
// no pod left and its route on the paused responder, it is Paused, and the release is Ready as
// AllComponentsCertified, which the API reads as the pause done. The certification is not made
// again for the same intent.
func TestAPausedComponentIsPausedOnlyOnceTheChainCertifiesThePause(t *testing.T) {
	scale := &stubScale{}
	f := pausedFixture(t, scale, true)
	ns := f.release.Namespace

	f.passes(t)
	if dep := deploymentOf(t, ns, "app"); dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0 {
		t.Fatalf("the paused root was created at %v replicas, want 0", dep.Spec.Replicas)
	}
	cond, comp := f.ready(t)
	if comp.State != loopruntimev1.ComponentProgressing || comp.Reason != string(health.ReasonPauseNotCertified) || cond == nil || cond.Status == metav1.ConditionTrue {
		t.Fatalf("at zero, with the chain not certifying: Ready %+v, component %+v; want PauseNotCertified and not Ready", cond, comp)
	}

	scale.setGuard(true)
	f.passes(t)
	cond, comp = f.ready(t)
	if comp.State != loopruntimev1.ComponentPaused || comp.Reason != string(health.ReasonPaused) {
		t.Fatalf("with the pause certified: component %+v; want Paused", comp)
	}
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != releaseapply.ReasonAllComponentsCertified {
		t.Fatalf("with the pause certified: Ready %+v; want True as %s", cond, releaseapply.ReasonAllComponentsCertified)
	}
	pauses, floors := scale.calls()
	if floors != 0 {
		t.Fatalf("a paused component's floor was certified %d times", floors)
	}
	f.passes(t)
	if again, _ := scale.calls(); again != pauses {
		t.Fatalf("the pause was certified again for the same intent: %d calls, then %d", pauses, again)
	}
	if _, comp = f.ready(t); comp.State != loopruntimev1.ComponentPaused {
		t.Fatalf("the pass after the certification: component %+v; want still Paused", comp)
	}
}

// Every App namespace holds the platform Services a route may lead to once the first revision
// is applied: the ExternalName Services of the paused responder and of the interceptor, under
// the names and hosts the cell's admission takes, labelled with the environment's identity.
func TestTheFirstRevisionLeavesThePlatformServicesInItsNamespace(t *testing.T) {
	f := pausedFixture(t, &stubScale{}, true)
	f.passes(t)
	for _, want := range releaseapply.PlatformServices(f.release.Namespace, f.release.Spec.Identity) {
		got := &corev1.Service{}
		if err := admin.Get(context.Background(), client.ObjectKeyFromObject(want), got); err != nil {
			t.Fatalf("Service %s: %v", want.Name, err)
		}
		if got.Spec.Type != corev1.ServiceTypeExternalName || got.Spec.ExternalName != want.Spec.ExternalName {
			t.Fatalf("Service %s is %s %q, want ExternalName %q", got.Name, got.Spec.Type, got.Spec.ExternalName, want.Spec.ExternalName)
		}
		if got.Labels[celldelivery.EnvironmentUIDLabel] != f.release.Spec.Identity.EnvironmentUID {
			t.Fatalf("Service %s has labels %v, want the environment's identity", got.Name, got.Labels)
		}
	}
	if names := []string{cellapi.PausedServiceName, cellapi.InterceptorServiceName}; len(releaseapply.PlatformServices("ns", f.release.Spec.Identity)) != len(names) {
		t.Fatalf("the platform Services are not %v", names)
	}
}

// A paused component with a pod of its Deployment still running is not Paused: a pod in its
// grace period still takes work, whatever the scale says.
func TestAPausedComponentWithAPodLeftIsNotPaused(t *testing.T) {
	scale := &stubScale{guard: true}
	f := pausedFixture(t, scale, true)
	ns := f.release.Namespace
	f.passes(t)
	scaleTo(t, ns, "app", 0)
	dep := deploymentOf(t, ns, "app")
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "app-left", Labels: dep.Spec.Template.Labels},
		Spec:       *dep.Spec.Template.Spec.DeepCopy(),
	}
	if err := admin.Create(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	f.passes(t)
	cond, comp := f.ready(t)
	if comp.State != loopruntimev1.ComponentProgressing || comp.Reason != string(health.ReasonPausedPodsRemain) || cond.Status == metav1.ConditionTrue {
		t.Fatalf("with a pod left: Ready %+v, component %+v; want PausedPodsRemain and not Ready", cond, comp)
	}
}

// A paused component whose route still leads to its own Service is Stalled: the revision does
// not pause it as it says, and no later read changes that.
func TestAPausedComponentWhoseRouteLeadsElsewhereStalls(t *testing.T) {
	scale := &stubScale{guard: true}
	f := componentOf(t, func(ns string) []byte {
		snap, err := celldelivery.ParseSnapshot(scaledServer(t, ns, false))
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range snap.Objects {
			if o.Manifest["kind"] == "ScaledObject" {
				o.Manifest["metadata"].(map[string]any)["annotations"] = map[string]any{cellapi.PausedReplicasAnnotation: cellapi.PausedReplicas}
			}
		}
		pauseRoots(snap, true)
		b, err := celldelivery.EncodeSnapshot(snap)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}, proves())
	f.applier.Scale = scale
	f.passes(t)
	_, comp := f.ready(t)
	if comp.State != loopruntimev1.ComponentStalled || comp.Reason != string(health.ReasonRouteNotPaused) {
		t.Fatalf("a paused component routed to its own Service: component %+v; want Stalled as RouteNotPaused", comp)
	}
	if pauses, _ := scale.calls(); pauses != 0 {
		t.Fatalf("the pause of a component whose route is not paused was certified %d times", pauses)
	}
}

// Without a scale chain, nothing a ScaledObject scales is certified: a paused component is
// Unknown, and so is a running one, rather than Ready on a floor nobody certified.
func TestWithoutAScaleChainAScaledComponentIsUnknown(t *testing.T) {
	for _, paused := range []bool{true, false} {
		t.Run(fmt.Sprintf("paused=%t", paused), func(t *testing.T) {
			f := pausedFixture(t, nil, paused)
			f.passes(t)
			if !paused {
				f.rollOut(t, true)
				f.passes(t)
			}
			cond, comp := f.ready(t)
			if comp.State != loopruntimev1.ComponentUnknown || comp.Reason != string(health.ReasonScaleChainUnconfigured) || cond.Status == metav1.ConditionTrue {
				t.Fatalf("Ready %+v, component %+v; want Unknown as ScaleChainUnconfigured", cond, comp)
			}
		})
	}
}

// A resumed component, scaled by the same ScaledObject without the paused count, is Ready only
// once the scale chain certified its floor (scalebounds.Chain.CertifyFloor): with its replicas
// running and its route proven, it stays FloorNotCertified until then, and is never Paused.
func TestAResumedComponentIsReadyOnlyOnceTheChainCertifiesItsFloor(t *testing.T) {
	scale := &stubScale{}
	f := pausedFixture(t, scale, false)
	f.passes(t)
	f.rollOut(t, true)
	f.passes(t)
	cond, comp := f.ready(t)
	if comp.State != loopruntimev1.ComponentProgressing || comp.Reason != string(health.ReasonFloorNotCertified) || cond.Status == metav1.ConditionTrue {
		t.Fatalf("with the floor not certified: Ready %+v, component %+v; want FloorNotCertified and not Ready", cond, comp)
	}
	scale.setGuard(true)
	f.passes(t)
	cond, comp = f.ready(t)
	if comp.State != loopruntimev1.ComponentReady || cond.Status != metav1.ConditionTrue || cond.Reason != releaseapply.ReasonAllComponentsReady {
		t.Fatalf("with the floor certified: Ready %+v, component %+v; want Ready as %s", cond, comp, releaseapply.ReasonAllComponentsReady)
	}
	if pauses, _ := scale.calls(); pauses != 0 {
		t.Fatalf("a running component's pause was certified %d times", pauses)
	}
	_, floors := scale.calls()
	f.passes(t)
	if _, again := scale.calls(); again != floors {
		t.Fatalf("the floor was certified again for the same intent: %d calls, then %d", floors, again)
	}
	if c := meta.FindStatusCondition(read(t, f.key).Status.Conditions, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("the pass after the certification: Ready %+v", c)
	}
}

// A certified floor settles: the certifying write is one the Deployment controller does not
// react to, so the health read after it is stable and the component is Ready within two
// passes, after which no pass writes the Deployment again. A certifying write that bumped the
// generation (an annotation does) would be read as a rollout the controller has not observed,
// and every pass would certify again and write again, for ever.
func TestACertifiedFloorSettlesAndTheDeploymentStaysStill(t *testing.T) {
	f := pausedFixture(t, &stubScale{guard: true}, false)
	ns := f.release.Namespace
	f.passes(t)
	f.rollOut(t, true)
	pass := func() {
		t.Helper()
		if _, err := f.reconciler.Reconcile(context.Background(), reconcile.Request{NamespacedName: f.key}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}
	ready := false
	for range 2 {
		pass()
		if _, comp := f.ready(t); comp.State == loopruntimev1.ComponentReady {
			ready = true
			break
		}
	}
	if cond, comp := f.ready(t); !ready {
		dep := deploymentOf(t, ns, "app")
		t.Fatalf("two passes after the rollout: Ready %+v, component %+v; Deployment at generation %d, observed %d", cond, comp, dep.Generation, dep.Status.ObservedGeneration)
	}
	still := deploymentOf(t, ns, "app").ResourceVersion
	for i := range 3 {
		pass()
		if now := deploymentOf(t, ns, "app").ResourceVersion; now != still {
			t.Fatalf("pass %d after Ready wrote the Deployment: resourceVersion %s, then %s", i+1, still, now)
		}
	}
	if _, comp := f.ready(t); comp.State != loopruntimev1.ComponentReady {
		t.Fatalf("three passes after Ready: component %+v", comp)
	}
}

// The root of a paused workload is created at zero replicas, through the scale chain, and stays
// there on every later pass, although the render declares no replicas for a scaled Deployment:
// an apply that dropped the replicas the CREATE set would take the Deployment to one, which the
// scale guard refuses while the pause holds it at zero.
func TestAPausedRootIsCreatedAtZeroAndStaysThere(t *testing.T) {
	f := pausedFixture(t, &stubScale{guard: true}, true)
	ns := f.release.Namespace
	for pass := range 3 {
		f.passes(t)
		if dep := deploymentOf(t, ns, "app"); dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0 {
			t.Fatalf("after pass %d the paused root is at %v replicas, want 0", pass, dep.Spec.Replicas)
		}
	}
	so := &unstructured.Unstructured{}
	so.SetGroupVersionKind(scalebounds.ScaledObjectGVK)
	name := scalebounds.ScaledObjectName(deploymentOf(t, ns, "app").Name)
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, so); err != nil {
		t.Fatal(err)
	}
	if so.GetAnnotations()[cellapi.PausedReplicasAnnotation] != cellapi.PausedReplicas {
		t.Fatalf("the ScaledObject has annotations %v, want the paused count", so.GetAnnotations())
	}
	if _, comp := f.ready(t); comp.State != loopruntimev1.ComponentPaused {
		t.Fatalf("component %+v; want Paused", comp)
	}
}

// scaleAfterRead is a reader that, once, right after the pass's read of the replicas it keeps
// (leaveReplicas), lets KEDA's HPA scale the Deployment: the write lands between the read the
// apply decided on and the read the apply is conditional on.
type scaleAfterRead struct {
	client.Reader
	once  sync.Once
	scale func()
	// under, when set, names a function the read must also be made from.
	under string
}

func (r *scaleAfterRead) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := r.Reader.Get(ctx, key, obj, opts...)
	if _, ok := obj.(*appsv1.Deployment); ok && err == nil && calledFrom("leaveReplicas") && calledFrom("applyObjects") && (r.under == "" || calledFrom(r.under)) {
		r.once.Do(r.scale)
	}
	return err
}

// calledFrom reports whether a function whose name ends in name is on the caller's stack.
func calledFrom(name string) bool {
	pcs := make([]uintptr, 16)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, "."+name) {
			return true
		}
		if !more {
			return false
		}
	}
}

// A pass keeps the replicas of a scaled Deployment only on the read its apply is conditional
// on: when KEDA's HPA scales the Deployment after the pass read the replicas it keeps, the
// apply does not take the scale back, nor stall on the field the HPA now owns; the pass reads
// again and leaves the replicas to the HPA.
func TestAScaleBetweenTheReadAndTheApplyIsNotTakenBack(t *testing.T) {
	f := pausedFixture(t, &stubScale{guard: true}, false)
	ns := f.release.Namespace
	f.passes(t)
	name := deploymentOf(t, ns, "app").Name
	f.applier.Reader = &scaleAfterRead{Reader: f.applier.Reader, scale: func() { scaleTo(t, ns, "app", 2) }}
	// The scale itself makes the pass's apply of the replicas it kept, one, store something.
	for range 4 {
		if _, err := f.reconciler.Reconcile(context.Background(), reconcile.Request{NamespacedName: f.key}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}
	if c := meta.FindStatusCondition(read(t, f.key).Status.Conditions, loopruntimev1.TypeStalled); c != nil && c.Status == metav1.ConditionTrue {
		t.Fatalf("the release stalled: %s: %s", c.Reason, c.Message)
	}
	if dep := deploymentOf(t, ns, "app"); dep.Spec.Replicas == nil || *dep.Spec.Replicas != 2 {
		t.Fatalf("deployment %s is at %v replicas, want the HPA's 2", name, dep.Spec.Replicas)
	}
}

// scaledShared is scaledSnapshotOf with the Deployment scaled by its canonical ScaledObject
// between one replica and maximum, as the operator's render emits it: the Deployment carries
// no replicas. Every revision of it reuses the workload root of scaleContent.
func scaledShared(t *testing.T, namespace string, maximum int64) []byte {
	t.Helper()
	snap, err := celldelivery.ParseSnapshot(scaledSnapshotOf(t, namespace, scaleContent, 1, false))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range snap.Objects {
		if o.Manifest["kind"] == "Deployment" {
			unstructured.RemoveNestedField(o.Manifest, "spec", "replicas")
		}
	}
	snap.Objects = append(snap.Objects, celldelivery.SnapshotObject{Root: "web-workload", Manifest: map[string]any{
		"apiVersion": "keda.sh/v1alpha1", "kind": "ScaledObject", "metadata": map[string]any{"name": "web-scaledobject", "namespace": namespace},
		"spec": map[string]any{"scaleTargetRef": map[string]any{"name": "web"}, "minReplicaCount": int64(1), "maxReplicaCount": maximum,
			"triggers": []any{map[string]any{"type": "cpu", "metricType": "Utilization", "metadata": map[string]any{"value": "70"}}}},
	}})
	b, err := celldelivery.EncodeSnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := celldelivery.ParseSnapshot(b); err != nil {
		t.Fatalf("the fixture's snapshot: %v", err)
	}
	return b
}

// The restore of the confirmed revision on a root it shares with an abandoned candidate keeps
// the replicas of the scaled Deployment only on the read its write is conditional on, as a
// pass does: when KEDA's HPA scales the Deployment after the restore read the replicas it
// keeps, the restore does not end on the field the HPA now owns, and the Deployment keeps the
// HPA's replicas.
func TestARestoreDoesNotTakeBackAScaleBetweenItsReadAndItsWrite(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return scaledShared(t, ns, 2) }})
	f.applier.Scale = &stubScale{guard: true}
	f.confirmFirst(t)
	f.deliver(t, 2, scaledShared(t, f.release.Namespace, 3))
	f.pass(t, "the pass of revision 2")
	if rec := f.record(t); rec.Candidate != 2 || rec.Snapshots[2]["web-workload"] != workloadRoot {
		t.Fatalf("record candidate %d with snapshot %v, want revision 2 reusing %s", rec.Candidate, rec.Snapshots[2], workloadRoot)
	}
	ns := f.release.Namespace
	name := f.deployment(t).Name
	f.applier.Reader = &scaleAfterRead{Reader: f.applier.Reader, under: "writeShared", scale: func() {
		ctx := context.Background()
		dep := f.deployment(t)
		scale := &autoscalingv1.Scale{}
		if err := admin.SubResource("scale").Get(ctx, dep, scale); err != nil {
			t.Error(err)
			return
		}
		scale.Spec.Replicas = 2
		if err := admin.SubResource("scale").Update(ctx, dep, client.WithSubResourceBody(scale), client.FieldOwner("keda-operator")); err != nil {
			t.Error(err)
		}
	}}
	err := f.applier.Abandon(context.Background(), read(t, f.key()), 2)
	if errors.Is(err, barrier.ErrFieldOwned) {
		t.Fatalf("the restore ended on the replicas the HPA wrote after its read: %v", err)
	}
	if err != nil {
		// The restore read again: the next call restores and abandons.
		if err = f.applier.Abandon(context.Background(), read(t, f.key()), 2); err != nil {
			t.Fatalf("abandon revision 2 after the restore read again: %v", err)
		}
	}
	if got := f.replicas(t); got != 2 {
		t.Fatalf("deployment %s/%s is at %d replicas after the restore, want the HPA's 2", ns, name, got)
	}
}
