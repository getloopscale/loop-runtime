// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/health"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// appImage is the image of the test's component, pinned by digest like every test image;
// appImageID is the digest the node reports it pulled.
const (
	appImage   = "registry.example/app@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	appImageID = appImage
)

// componentSnapshot is a snapshot of one long-running component, app, in namespace: a server
// delivered directly with its Service and the IngressRoute of its host, or a worker.
func componentSnapshot(t *testing.T, namespace string, server bool) []byte {
	t.Helper()
	content := strings.Repeat("a", 64)
	one := int64(1)
	labels := map[string]any{"app": "app"}
	deployment := map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "app", "namespace": namespace},
		"spec": map[string]any{
			"replicas": int64(1),
			"selector": map[string]any{"matchLabels": labels},
			"template": map[string]any{
				"metadata": map[string]any{"labels": labels},
				"spec": map[string]any{"containers": []any{map[string]any{
					"name": "app", "image": appImage,
					"ports": []any{map[string]any{"name": "http", "containerPort": int64(8080), "protocol": "TCP"}},
				}}},
			},
		},
	}
	workload := celldelivery.SnapshotRoot{Name: "app-workload", Unit: loopruntimev1.OwnershipUnitWorkload, Content: content,
		RefersTo: []string{"app"}, MinReplicas: &one, Delivery: celldelivery.DeliveryDirect}
	snap := celldelivery.Snapshot{
		SchemaVersion: celldelivery.SnapshotSchemaVersion,
		Roots:         []celldelivery.SnapshotRoot{{Name: "app", Unit: loopruntimev1.OwnershipUnitComponent, Content: content, RefersTo: []string{}}},
		Objects:       []celldelivery.SnapshotObject{{Root: "app-workload", Manifest: deployment}},
	}
	if server {
		workload.Role, workload.DirectReason = celldelivery.RoleServer, celldelivery.DirectEnvironment
		snap.Roots = append(snap.Roots, workload, celldelivery.SnapshotRoot{Name: "app-routes", Unit: loopruntimev1.OwnershipUnitRoutes,
			Content: content, RefersTo: []string{"app-workload"}})
		snap.Objects = append(snap.Objects,
			celldelivery.SnapshotObject{Root: "app-workload", Manifest: map[string]any{
				"apiVersion": "v1", "kind": "Service",
				"metadata": map[string]any{"name": "app", "namespace": namespace},
				"spec": map[string]any{"selector": labels, "ports": []any{map[string]any{
					"name": "http", "port": int64(80), "targetPort": int64(8080), "protocol": "TCP"}}},
			}},
			// The workload's revision Middleware: the cell sets the revision its instance was
			// created for, which every answer through the routes carries.
			celldelivery.SnapshotObject{Root: "app-workload", Manifest: map[string]any{
				"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
				"metadata": map[string]any{"name": "app-revision", "namespace": namespace},
				"spec":     map[string]any{"headers": map[string]any{"customResponseHeaders": map[string]any{celldelivery.RevisionHeader: ""}}},
			}},
			// A Middleware of the routes, which sends requests nowhere.
			celldelivery.SnapshotObject{Root: "app-routes", Manifest: map[string]any{
				"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
				"metadata": map[string]any{"name": "app-body-limit", "namespace": namespace},
				"spec":     map[string]any{"buffering": map[string]any{"maxRequestBodyBytes": int64(1048576)}},
			}},
			celldelivery.SnapshotObject{Root: "app-routes", Manifest: map[string]any{
				"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
				"metadata": map[string]any{"name": "app", "namespace": namespace},
				"spec": map[string]any{"entryPoints": []any{"websecure"}, "routes": []any{map[string]any{
					"kind": "Rule", "match": "Host(`app.apps.example.com`)", "priority": int64(10),
					"middlewares": []any{map[string]any{"name": "app-body-limit", "namespace": namespace},
						map[string]any{"name": "app-revision", "namespace": namespace}},
					"services": []any{map[string]any{"name": "app", "port": int64(80)}},
				}}},
			}})
	} else {
		workload.Role, workload.DirectReason = celldelivery.RoleWorker, celldelivery.DirectWorker
		snap.Roots = append(snap.Roots, workload)
	}
	// The order the snapshot keeps: roots by name, objects by root, apiVersion, kind and name.
	slices.SortFunc(snap.Roots, func(a, b celldelivery.SnapshotRoot) int { return strings.Compare(a.Name, b.Name) })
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

// stubProver is a route prover that answers what the test says, and counts its calls.
type stubProver struct {
	mu    sync.Mutex
	calls int
	// answer, given the expectation, is the proof and the error the prover returns.
	answer func(c releaseapply.Component, exp health.Expectation) (health.RouteProof, error)
}

func (p *stubProver) Prove(_ context.Context, c releaseapply.Component, exp health.Expectation) (health.RouteProof, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	return p.answer(c, exp)
}

// proves is a prover that proves the route of the expectation it is asked about.
func proves() *stubProver {
	return &stubProver{answer: func(_ releaseapply.Component, exp health.Expectation) (health.RouteProof, error) {
		return health.RouteProof{Release: exp.Release, Component: exp.Component, DeploymentUID: exp.DeploymentUID,
			ServiceUID: exp.ServiceUID, RouteDigest: exp.RouteDigest}, nil
	}}
}

// componentFixture is a release of one long-running component, with the reconciler that runs
// its effects through the barrier.
type componentFixture struct {
	*effectsFixture
	reconciler *releaseapply.Reconciler
	key        types.NamespacedName
}

func componentFor(t *testing.T, server bool, routes releaseapply.RouteProver) *componentFixture {
	t.Helper()
	return componentOf(t, func(ns string) []byte { return componentSnapshot(t, ns, server) }, routes)
}

// componentOf is componentFor for a snapshot of the test's own, of one component named app.
func componentOf(t *testing.T, snapshot func(namespace string) []byte, routes releaseapply.RouteProver) *componentFixture {
	t.Helper()
	f := effectsFor(t, faults{snapshot: snapshot})
	if routes != nil {
		f.applier.Routes = routes
	}
	ctx := context.Background()
	// The pods of the test's rollout are admitted under the namespace's default ServiceAccount.
	if err := admin.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: f.release.Namespace, Name: "default"}}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	r, err := releaseapply.New(releaseapply.Reconciler{Client: f.operator, Reader: admin, Effects: f.applier, Events: events.NewFakeRecorder(10)})
	if err != nil {
		t.Fatal(err)
	}
	return &componentFixture{effectsFixture: f, reconciler: r, key: types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}}
}

// passes runs the reconciler until a pass reaches the effects' health read: the finalizer and
// the intent come first, each a pass of its own.
func (f *componentFixture) passes(t *testing.T) reconcile.Result {
	t.Helper()
	var res reconcile.Result
	for range 6 {
		var err error
		if res, err = f.reconciler.Reconcile(context.Background(), reconcile.Request{NamespacedName: f.key}); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if len(read(t, f.key).Status.Components) > 0 && res.RequeueAfter > 0 {
			// Once more, so the pass after a status write reads what it wrote.
			if res, err = f.reconciler.Reconcile(context.Background(), reconcile.Request{NamespacedName: f.key}); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			return res
		}
	}
	t.Fatalf("no pass recorded the health of the components: %+v", read(t, f.key).Status)
	return res
}

// ready is the Ready condition of the release, and its one component.
func (f *componentFixture) ready(t *testing.T) (*metav1.Condition, loopruntimev1.ComponentStatus) {
	t.Helper()
	st := read(t, f.key).Status
	if len(st.Components) != 1 {
		t.Fatalf("status.components %+v, want app alone", st.Components)
	}
	return meta.FindStatusCondition(st.Conditions, loopruntimev1.TypeReady), st.Components[0]
}

// rollOut does what the Deployment, ReplicaSet and EndpointSlice controllers and the kubelet
// do for the component's Deployment, which envtest does not run: a ReplicaSet of its
// template, its pods running and ready, the Deployment's status, and for a server the
// EndpointSlice of its Service. The objects are the cluster's, written as the admin.
func (f *componentFixture) rollOut(t *testing.T, server bool) {
	t.Helper()
	ns := f.release.Namespace
	var svc *corev1.Service
	if server {
		svc = serviceOf(t, ns, "app")
	}
	f.rollOutInstance(t, deploymentOf(t, ns, "app"), svc, "h1", "10.0.0.1")
}

// rollOutInstance is rollOut for one instance: its Deployment, and for a server its Service,
// with the ReplicaSet of the hash given and one pod at ip.
func (f *componentFixture) rollOutInstance(t *testing.T, dep *appsv1.Deployment, svc *corev1.Service, hash, ip string) {
	t.Helper()
	ctx, ns := context.Background(), f.release.Namespace
	tmpl := *dep.Spec.Template.DeepCopy()
	tmpl.Labels = map[string]string{appsv1.DefaultDeploymentUniqueLabelKey: hash}
	for k, v := range dep.Spec.Template.Labels {
		tmpl.Labels[k] = v
	}
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: dep.Name + "-" + hash, Labels: tmpl.Labels,
			Annotations:     map[string]string{"deployment.kubernetes.io/revision": "1"},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(dep, appsv1.SchemeGroupVersion.WithKind("Deployment"))}},
		Spec: appsv1.ReplicaSetSpec{Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: tmpl.Labels}, Template: tmpl},
	}
	if err := admin.Create(ctx, rs); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: dep.Name + "-" + hash + "-a", Labels: tmpl.Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}},
		Spec: tmpl.Spec,
	}
	if err := admin.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip, PodIPs: []corev1.PodIP{{IP: ip}},
		Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}, {Type: corev1.ContainersReady, Status: corev1.ConditionTrue}},
		ContainerStatuses: []corev1.ContainerStatus{{Name: "app", Image: tmpl.Spec.Containers[0].Image, ImageID: tmpl.Spec.Containers[0].Image, Ready: true,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}
	if err := admin.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	rs.Status = appsv1.ReplicaSetStatus{Replicas: 1, ReadyReplicas: 1, AvailableReplicas: 1, FullyLabeledReplicas: 1, ObservedGeneration: rs.Generation}
	if err := admin.Status().Update(ctx, rs); err != nil {
		t.Fatal(err)
	}
	dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1,
		Conditions: []appsv1.DeploymentCondition{
			{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "NewReplicaSetAvailable"},
			{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "MinimumReplicasAvailable"}}}
	if err := admin.Status().Update(ctx, dep); err != nil {
		t.Fatal(err)
	}
	if svc == nil {
		return
	}
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: svc.Name + "-x", Labels: map[string]string{discoveryv1.LabelServiceName: svc.Name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(svc, corev1.SchemeGroupVersion.WithKind("Service"))}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: ptr.To("http"), Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(int32(8080))}},
		Endpoints: []discoveryv1.Endpoint{{Addresses: []string{ip}, Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)},
			TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: ns, Name: pod.Name, UID: pod.UID}}},
	}
	if err := admin.Create(ctx, slice); err != nil {
		t.Fatal(err)
	}
}

// A worker's release is Ready only once its replicas are: the pass that applies it records
// the component Progressing and the release not Ready, and the pass after its pod is ready
// records it Ready, for the intent's revision.
func TestAWorkerIsReadyOnlyOnceItsReplicasAre(t *testing.T) {
	f := componentFor(t, false, nil)
	res := f.passes(t)
	cond, comp := f.ready(t)
	if cond == nil || cond.Status == metav1.ConditionTrue || comp.State == loopruntimev1.ComponentReady {
		t.Fatalf("before any replica runs: Ready %+v, component %+v; want neither ready", cond, comp)
	}
	if comp.Name != "app" || comp.Role != string(health.RoleWorkerReplicas) || comp.Revision != f.release.Spec.Revision || comp.Epoch != f.release.Spec.Epoch {
		t.Fatalf("component %+v, want app as %s for epoch %d revision %d", comp, health.RoleWorkerReplicas, f.release.Spec.Epoch, f.release.Spec.Revision)
	}
	if res.RequeueAfter != releaseapply.HealthRetry {
		t.Fatalf("a component on its way is read again after %s, want %s", res.RequeueAfter, releaseapply.HealthRetry)
	}
	f.rollOut(t, false)
	f.passes(t)
	cond, comp = f.ready(t)
	if cond == nil || cond.Status != metav1.ConditionTrue || comp.State != loopruntimev1.ComponentReady {
		t.Fatalf("with its replica ready: Ready %+v, component %+v; want both ready", cond, comp)
	}
	if cond.Reason != releaseapply.ReasonAllComponentsReady || cond.ObservedGeneration != read(t, f.key).Generation {
		t.Fatalf("Ready %+v, want %s at the release's generation", cond, releaseapply.ReasonAllComponentsReady)
	}
}

// A server is Ready only with the proof of its route (B27) for its own Deployment, Service
// and routes: with no prover, with a prover that cannot prove it yet and with a proof of
// another Service or route, it stays RouteNotProven.
func TestAServerIsReadyOnlyWithTheProofOfItsRoute(t *testing.T) {
	cases := []struct {
		name   string
		prover *stubProver
		ready  bool
	}{
		{"no prover", nil, false},
		{"not proven yet", &stubProver{answer: func(releaseapply.Component, health.Expectation) (health.RouteProof, error) {
			return health.RouteProof{}, fmt.Errorf("router 0 answered 404: %w", releaseapply.ErrRouteNotProven)
		}}, false},
		{"proof of another Service", &stubProver{answer: func(_ releaseapply.Component, exp health.Expectation) (health.RouteProof, error) {
			p := proves()
			proof, err := p.answer(releaseapply.Component{}, exp)
			proof.ServiceUID = "another-service"
			return proof, err
		}}, false},
		{"proof of another route", &stubProver{answer: func(_ releaseapply.Component, exp health.Expectation) (health.RouteProof, error) {
			proof, err := proves().answer(releaseapply.Component{}, exp)
			proof.RouteDigest = strings.Repeat("0", 64)
			return proof, err
		}}, false},
		{"proof of its route", proves(), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var routes releaseapply.RouteProver
			if tc.prover != nil {
				routes = tc.prover
			}
			f := componentFor(t, true, routes)
			f.passes(t)
			if tc.prover != nil && tc.prover.calls != 0 {
				t.Fatalf("the prover was asked %d times while no replica runs", tc.prover.calls)
			}
			f.rollOut(t, true)
			res := f.passes(t)
			cond, comp := f.ready(t)
			// Only a prover changes what keeps a server from Ready on its route.
			if want := releaseapply.HealthRecheck; tc.prover == nil && res.RequeueAfter != want {
				t.Fatalf("a server with no prover is read again after %s, want %s", res.RequeueAfter, want)
			}
			if comp.Role != string(health.RoleServerDirect) {
				t.Fatalf("component %+v, want role %s", comp, health.RoleServerDirect)
			}
			if got := cond != nil && cond.Status == metav1.ConditionTrue; got != tc.ready {
				t.Fatalf("Ready %+v, component %+v; want ready %v", cond, comp, tc.ready)
			}
			if !tc.ready && comp.Reason != string(health.ReasonRouteNotProven) {
				t.Fatalf("component %+v, want %s", comp, health.ReasonRouteNotProven)
			}
			if tc.prover != nil && tc.prover.calls == 0 {
				t.Fatal("the prover was never asked")
			}
		})
	}
}

// The prover is asked about the server's own objects: the Deployment and the Service its
// root controls, by UID, and the digest of the IngressRoute that sends requests to it.
func TestTheProverIsAskedAboutTheServersOwnObjects(t *testing.T) {
	var got health.Expectation
	var routes []string
	prover := &stubProver{answer: func(c releaseapply.Component, exp health.Expectation) (health.RouteProof, error) {
		got = exp
		routes = nil
		for _, r := range c.Routes {
			routes = append(routes, r.GetName())
		}
		return proves().answer(c, exp)
	}}
	f := componentFor(t, true, prover)
	f.passes(t)
	f.rollOut(t, true)
	f.passes(t)
	ns := f.release.Namespace
	dep, svc := deploymentOf(t, ns, "app"), serviceOf(t, ns, "app")
	if got.DeploymentUID != dep.UID || got.ServiceUID != svc.UID || got.RouteDigest == "" || len(routes) != 1 || !isInstanceOf(routes[0], "app") {
		t.Fatalf("the prover was asked about %+v and routes %v; want Deployment %s, Service %s and IngressRoute app", got, routes, dep.UID, svc.UID)
	}
}

// The objects of a component are those its root controls, by UID: a Deployment or a Service
// of the component's name that another owner controls is not the component, ready or not.
func TestObjectsItsRootDoesNotControlAreNotTheComponent(t *testing.T) {
	var seen releaseapply.Component
	prover := &stubProver{answer: func(c releaseapply.Component, exp health.Expectation) (health.RouteProof, error) {
		seen = c
		return proves().answer(c, exp)
	}}
	f := componentFor(t, true, prover)
	f.passes(t)
	f.rollOut(t, true)
	f.passes(t)
	if cond, _ := f.ready(t); cond == nil || cond.Status != metav1.ConditionTrue || seen.Owner == nil {
		t.Fatalf("the server is not Ready to start with: %+v", cond)
	}
	ctx := context.Background()
	rule := f.applier.RuleOf(health.RoleServerDirect)
	// Another root: neither the Deployment nor the Service is its.
	other := seen
	other.Owner = seen.Owner.DeepCopy()
	other.Owner.UID = "another-root"
	if res, err := rule.Evaluate(ctx, other); err != nil || res.Status == health.StatusReady || res.Reason != health.ReasonWorkloadReplaced {
		t.Fatalf("a Deployment another root controls: %+v, %v; want %s", res, err, health.ReasonWorkloadReplaced)
	}
	// The Service's controller is another owner, as if another writer replaced it.
	svc := serviceOf(t, f.release.Namespace, "app")
	svc.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: "another-owner", Controller: ptr.To(true)}}
	if err := admin.Update(ctx, svc); err != nil {
		t.Fatal(err)
	}
	if res, err := rule.Evaluate(ctx, seen); err != nil || res.Status == health.StatusReady || res.Reason != health.ReasonServiceReplaced {
		t.Fatalf("a Service another owner controls: %+v, %v; want %s", res, err, health.ReasonServiceReplaced)
	}
}

// ruleFunc is a ComponentRule of a test.
type ruleFunc func(ctx context.Context, c releaseapply.Component) (health.Result, error)

func (f ruleFunc) Evaluate(ctx context.Context, c releaseapply.Component) (health.Result, error) {
	return f(ctx, c)
}

// A rule of a role decides its components in place of the replica rule, and its result
// certifies only the component and the release it was asked about: a Ready of another
// revision or another component is recorded Unknown, and the release is not Ready. A role
// whose rule is taken away has none, and its component is never Ready.
func TestARuleCertifiesOnlyTheComponentItWasAskedAbout(t *testing.T) {
	cases := []struct {
		name   string
		rule   releaseapply.ComponentRule
		ready  bool
		reason health.Reason
	}{
		{"ready for its component", ruleFunc(func(_ context.Context, c releaseapply.Component) (health.Result, error) {
			return health.Result{Component: c.Name, Role: c.Role, Release: c.Health, Status: health.StatusReady, Reason: health.ReasonReady}, nil
		}), true, health.ReasonReady},
		{"ready for the next revision", ruleFunc(func(_ context.Context, c releaseapply.Component) (health.Result, error) {
			next := c.Health
			next.Revision++
			return health.Result{Component: c.Name, Role: c.Role, Release: next, Status: health.StatusReady, Reason: health.ReasonReady}, nil
		}), false, health.ReasonInvalidExpectation},
		{"ready for another component", ruleFunc(func(_ context.Context, c releaseapply.Component) (health.Result, error) {
			return health.Result{Component: "other", Role: c.Role, Release: c.Health, Status: health.StatusReady, Reason: health.ReasonReady}, nil
		}), false, health.ReasonInvalidExpectation},
		{"no rule", nil, false, health.ReasonUnsupportedRole},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := componentFor(t, false, nil)
			f.applier.Rules = map[health.Role]releaseapply.ComponentRule{health.RoleWorkerReplicas: tc.rule}
			f.passes(t)
			f.rollOut(t, false)
			f.passes(t)
			cond, comp := f.ready(t)
			if got := cond != nil && cond.Status == metav1.ConditionTrue; got != tc.ready || comp.Reason != string(tc.reason) {
				t.Fatalf("Ready %+v, component %+v; want ready %v with %s", cond, comp, tc.ready, tc.reason)
			}
		})
	}
}

// A component whose health cannot be read is Unknown at once, whatever it was before: its
// release stops being Ready, the status says why, the other components are still recorded
// as they are, and the health is read again at the slow pace.
func TestAComponentThatCannotBeReadIsUnknown(t *testing.T) {
	failing := false
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return manyWorkers(t, ns, 2) }})
	f.applier.Rules = map[health.Role]releaseapply.ComponentRule{health.RoleWorkerReplicas: ruleFunc(func(_ context.Context, c releaseapply.Component) (health.Result, error) {
		if failing && c.Name == "w000" {
			return health.Result{}, errors.New("list the pods: the API server is unavailable")
		}
		return health.Result{Component: c.Name, Role: c.Role, Release: c.Health, Status: health.StatusReady, Reason: health.ReasonReady}, nil
	})}
	r, err := releaseapply.New(releaseapply.Reconciler{Client: f.operator, Reader: admin, Effects: f.applier, Events: events.NewFakeRecorder(10)})
	if err != nil {
		t.Fatal(err)
	}
	cf := &componentFixture{effectsFixture: f, reconciler: r, key: types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}}
	cf.passes(t)
	if cond := meta.FindStatusCondition(read(t, cf.key).Status.Conditions, loopruntimev1.TypeReady); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("Ready %+v, want True to start with", cond)
	}
	failing = true
	res, err := cf.reconciler.Reconcile(context.Background(), reconcile.Request{NamespacedName: cf.key})
	if err != nil || res.RequeueAfter != releaseapply.HealthRecheck {
		t.Fatalf("a pass that could not read a component: %+v, %v; want the next read after %s", res, err, releaseapply.HealthRecheck)
	}
	st := read(t, cf.key).Status
	if cond := meta.FindStatusCondition(st.Conditions, loopruntimev1.TypeReady); cond == nil || cond.Status == metav1.ConditionTrue {
		t.Fatalf("Ready %+v after a read that failed, want False", cond)
	}
	byName := map[string]loopruntimev1.ComponentStatus{}
	for _, c := range st.Components {
		byName[c.Name] = c
	}
	if c := byName["w000"]; c.State != loopruntimev1.ComponentUnknown || c.Reason != releaseapply.ReasonHealthUnreadable || !strings.Contains(c.Message, "unavailable") {
		t.Fatalf("the component that could not be read: %+v; want Unknown with %s and the error", c, releaseapply.ReasonHealthUnreadable)
	}
	if c := byName["w001"]; c.State != loopruntimev1.ComponentReady {
		t.Fatalf("the other component: %+v; want it still recorded Ready", c)
	}
}

// A route prover that fails to ask, rather than saying the route is not proven yet, makes the
// server's health unreadable: it never passes for a route that is merely not proven.
func TestAProverThatFailsMakesTheServersHealthUnreadable(t *testing.T) {
	prover := &stubProver{answer: func(releaseapply.Component, health.Expectation) (health.RouteProof, error) {
		return health.RouteProof{}, errors.New("port forward to the router: connection refused")
	}}
	f := componentFor(t, true, prover)
	f.passes(t)
	f.rollOut(t, true)
	f.passes(t)
	if _, comp := f.ready(t); comp.State != loopruntimev1.ComponentUnknown || comp.Reason != releaseapply.ReasonHealthUnreadable {
		t.Fatalf("component %+v, want Unknown with %s", comp, releaseapply.ReasonHealthUnreadable)
	}
}

// An observation of objects that changed while they were read decides nothing, and is made
// again soon.
func TestAnObservationThatChangedWhileReadIsMadeAgainSoon(t *testing.T) {
	f := componentFor(t, false, nil)
	f.applier.Rules = map[health.Role]releaseapply.ComponentRule{health.RoleWorkerReplicas: ruleFunc(func(_ context.Context, c releaseapply.Component) (health.Result, error) {
		return health.Result{Component: c.Name, Role: c.Role, Release: c.Health, Status: health.StatusUnknown, Reason: health.ReasonChangedDuringReading}, nil
	})}
	if res := f.passes(t); res.RequeueAfter != releaseapply.HealthRetry {
		t.Fatalf("an observation that changed while read is made again after %s, want %s", res.RequeueAfter, releaseapply.HealthRetry)
	}
}

// A component of a role with no rule waits on nothing the next seconds change: it is read
// again at the slow pace.
func TestARoleWithNoRuleIsReadAgainSlowly(t *testing.T) {
	f := componentFor(t, false, nil)
	f.applier.Rules = map[health.Role]releaseapply.ComponentRule{health.RoleWorkerReplicas: nil}
	if res := f.passes(t); res.RequeueAfter != releaseapply.HealthRecheck {
		t.Fatalf("a role with no rule is read again after %s, want %s", res.RequeueAfter, releaseapply.HealthRecheck)
	}
}

// manyWorkers is a snapshot of n workers, each a workload root with its Deployment.
func manyWorkers(t *testing.T, namespace string, n int) []byte {
	return workersOf(t, namespace, n, "")
}

// workersOf is manyWorkers, each workload root referring to component root component when it
// is set.
func workersOf(t *testing.T, namespace string, n int, component string) []byte {
	t.Helper()
	one := int64(1)
	snap := celldelivery.Snapshot{SchemaVersion: celldelivery.SnapshotSchemaVersion}
	refers := []string{}
	if component != "" {
		refers = []string{component}
		snap.Roots = append(snap.Roots, celldelivery.SnapshotRoot{Name: component, Unit: loopruntimev1.OwnershipUnitComponent, Content: strings.Repeat("a", 64), RefersTo: []string{}})
	}
	for i := range n {
		name := fmt.Sprintf("w%03d", i)
		snap.Roots = append(snap.Roots, celldelivery.SnapshotRoot{Name: name, Unit: loopruntimev1.OwnershipUnitWorkload, Content: strings.Repeat("a", 64),
			RefersTo: refers, Role: celldelivery.RoleWorker, MinReplicas: &one, Delivery: celldelivery.DeliveryDirect, DirectReason: celldelivery.DirectWorker})
		labels := map[string]any{"app": name}
		snap.Objects = append(snap.Objects, celldelivery.SnapshotObject{Root: name, Manifest: map[string]any{
			"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": name, "namespace": namespace},
			"spec": map[string]any{"replicas": int64(1), "selector": map[string]any{"matchLabels": labels},
				"template": map[string]any{"metadata": map[string]any{"labels": labels},
					"spec": map[string]any{"containers": []any{map[string]any{"name": "app", "image": appImage}}}}},
		}})
	}
	b, err := celldelivery.EncodeSnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := celldelivery.ParseSnapshot(b); err != nil {
		t.Fatalf("the fixture's snapshot: %v", err)
	}
	return b
}

// A revision with more long-running components than status.components holds could never
// record its health: it stalls before any effect, saying so.
func TestARevisionWithMoreComponentsThanTheStatusHoldsStalls(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return manyWorkers(t, ns, loopruntimev1.MaxReleaseComponents+1) }})
	err := f.apply(t)
	stalledWith(t, f, releaseapply.ReasonSnapshotInvalid)
	if err != nil {
		t.Fatal(err)
	}
	if n := f.objectWrites(); n != 0 {
		t.Fatalf("%d object writes for a revision that cannot be certified, want none", n)
	}
}

// Two workloads of one component would be one entry of status.components, which is keyed by
// name: the revision stalls before any effect.
func TestARevisionWithTwoWorkloadsOfOneComponentStalls(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return workersOf(t, ns, 2, "app") }})
	err := f.apply(t)
	stalledWith(t, f, releaseapply.ReasonSnapshotInvalid)
	if err != nil {
		t.Fatal(err)
	}
	if n := f.objectWrites(); n != 0 {
		t.Fatalf("%d object writes for a revision that cannot be certified, want none", n)
	}
}

// isInstanceOf tells whether name is an instance name of base: base and the suffix the cell
// adds per root of the record (celldelivery.InstanceName).
func isInstanceOf(name, base string) bool {
	return strings.HasPrefix(name, base+"-") && len(name) == len(base)+9
}

// deploymentOf is the one Deployment of namespace the cell applied for base.
func deploymentOf(t *testing.T, namespace, base string) *appsv1.Deployment {
	t.Helper()
	var list appsv1.DeploymentList
	if err := admin.List(context.Background(), &list, client.InNamespace(namespace)); err != nil {
		t.Fatal(err)
	}
	for i := range list.Items {
		if isInstanceOf(list.Items[i].Name, base) {
			return &list.Items[i]
		}
	}
	t.Fatalf("no Deployment of %s in %s", base, namespace)
	return nil
}

// serviceOf is the one Service of namespace the cell applied for base.
func serviceOf(t *testing.T, namespace, base string) *corev1.Service {
	t.Helper()
	var list corev1.ServiceList
	if err := admin.List(context.Background(), &list, client.InNamespace(namespace)); err != nil {
		t.Fatal(err)
	}
	for i := range list.Items {
		if isInstanceOf(list.Items[i].Name, base) {
			return &list.Items[i]
		}
	}
	t.Fatalf("no Service of %s in %s", base, namespace)
	return nil
}

// withImage is snapshot with its one workload running image: the workload root's content
// changes with it. With newRoutes the routes root's content changes too, and the next
// revision has a routes root of its own; without it, the next revision keeps the routes root
// of the one before.
func withImage(t *testing.T, snapshot []byte, image string, newRoutes bool) []byte {
	t.Helper()
	snap, err := celldelivery.ParseSnapshot(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range snap.Roots {
		switch {
		case r.Unit == loopruntimev1.OwnershipUnitWorkload:
			snap.Roots[i].Content = strings.Repeat("e", 64)
		case r.Unit == loopruntimev1.OwnershipUnitRoutes && newRoutes:
			snap.Roots[i].Content = strings.Repeat("f", 64)
		}
	}
	for _, o := range snap.Objects {
		if o.Manifest["kind"] != "Deployment" {
			continue
		}
		containers, _, _ := unstructured.NestedSlice(o.Manifest, "spec", "template", "spec", "containers")
		containers[0].(map[string]any)["image"] = image
		if err := unstructured.SetNestedSlice(o.Manifest, containers, "spec", "template", "spec", "containers"); err != nil {
			t.Fatal(err)
		}
	}
	b, err := celldelivery.EncodeSnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A second revision of a server, whether it keeps the routes root of the first or has one of
// its own, has routes that lead to the confirmed instance until the promotion (#1505). Its
// component is still a server with a route: the expectation carries the digest of the routes
// the revision publishes, and the component waits for the proof of that route instead of
// being refused as an invalid expectation.
func TestASecondRevisionOfAServerHasARoute(t *testing.T) {
	for _, newRoutes := range []bool{false, true} {
		name := "keeps its routes root"
		if newRoutes {
			name = "has routes of its own"
		}
		t.Run(name, func(t *testing.T) {
			f := componentFor(t, true, nil)
			f.passes(t)
			ctx, env := context.Background(), releaseapply.Environment(f.release)
			if err := f.roots.Confirm(ctx, env, f.applier.Generation, 1); err != nil {
				t.Fatalf("confirm revision 1: %v", err)
			}
			f.deliver(t, 2, withImage(t, componentSnapshot(t, f.release.Namespace, true), "registry.example/app@sha256:"+strings.Repeat("b", 64), newRoutes))
			var comp loopruntimev1.ComponentStatus
			for pass := 0; ; pass++ {
				if pass == 10 {
					t.Fatalf("no pass recorded the health of revision 2: %+v", read(t, f.key).Status)
				}
				if _, err := f.reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: f.key}); err != nil {
					t.Fatalf("reconcile: %v", err)
				}
				if st := read(t, f.key).Status; len(st.Components) == 1 && st.Components[0].Revision == 2 {
					comp = st.Components[0]
					break
				}
			}
			rec := f.record(t)
			if rec.Candidate != 2 || rec.Snapshots[2]["app-workload"] == rec.Snapshots[1]["app-workload"] ||
				(rec.Snapshots[2]["app-routes"] == rec.Snapshots[1]["app-routes"]) == newRoutes {
				t.Fatalf("record candidate %d with snapshots %v, want revision 2 under a workload root of its own, and a routes root of its own %v",
					rec.Candidate, rec.Snapshots, newRoutes)
			}
			if comp.Role != string(health.RoleServerDirect) || comp.Reason == string(health.ReasonInvalidExpectation) {
				t.Fatalf("component of revision 2 %+v, want a server whose expectation holds the digest of its route", comp)
			}
		})
	}
}
