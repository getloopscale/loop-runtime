// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/health"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

// The certification of a release in a cell: the Deployment, ReplicaSet and EndpointSlice
// controllers and the kubelet are the cluster's own, so what the operator reads is what a cell
// shows. The route proof (B27) is a prover of the test in the first tests, and the cell's
// routers themselves in the last.

// healthSnapshot is a snapshot of one component, app: a server delivered directly with its
// Service and the IngressRoute of host, or a worker, running the cell's backend image.
func healthSnapshot(t *testing.T, ns, image, host string, server bool) []byte {
	t.Helper()
	content := strings.Repeat("a", 64)
	one := int64(1)
	labels := map[string]any{"app": "app"}
	deployment := map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "app", "namespace": ns},
		"spec": map[string]any{
			"replicas": int64(1),
			"selector": map[string]any{"matchLabels": labels},
			"template": map[string]any{
				"metadata": map[string]any{"labels": labels},
				"spec": map[string]any{
					"terminationGracePeriodSeconds": int64(0),
					"containers": []any{map[string]any{
						"name": "app", "image": image, "imagePullPolicy": "Never",
						"args":           []any{"-listen=0.0.0.0:8080"},
						"ports":          []any{map[string]any{"name": "http", "containerPort": int64(8080), "protocol": "TCP"}},
						"readinessProbe": map[string]any{"tcpSocket": map[string]any{"port": int64(8080)}, "periodSeconds": int64(1)},
						"resources":      map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "16Mi"}},
					}},
				},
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
				"metadata": map[string]any{"name": "app", "namespace": ns},
				"spec": map[string]any{"selector": labels, "ports": []any{map[string]any{
					"name": "http", "port": int64(80), "targetPort": int64(8080), "protocol": "TCP"}}},
			}},
			// The revision Middleware, whose header names the instance that answered.
			celldelivery.SnapshotObject{Root: "app-workload", Manifest: map[string]any{
				"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
				"metadata": map[string]any{"name": "app-revision", "namespace": ns},
				"spec":     map[string]any{"headers": map[string]any{"customResponseHeaders": map[string]any{celldelivery.RevisionHeader: ""}}},
			}},
			celldelivery.SnapshotObject{Root: "app-routes", Manifest: map[string]any{
				"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
				"metadata": map[string]any{"name": "app", "namespace": ns},
				"spec": map[string]any{"entryPoints": []any{"websecure"}, "routes": []any{map[string]any{
					"kind": "Rule", "match": "Host(`" + host + "`)", "priority": int64(10),
					"middlewares": []any{map[string]any{"name": "app-revision", "namespace": ns}},
					"services":    []any{map[string]any{"name": "app", "port": int64(80)}},
				}}},
			}})
	} else {
		workload.Role, workload.DirectReason = celldelivery.RoleWorker, celldelivery.DirectWorker
		snap.Roots = append(snap.Roots, workload)
	}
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
		t.Fatalf("the test's snapshot: %v", err)
	}
	return b
}

// kindProver proves a route once the test lets it, for the expectation it is asked about.
type kindProver struct{ proven func() bool }

func (p kindProver) Prove(_ context.Context, _ releaseapply.Component, exp health.Expectation) (health.RouteProof, error) {
	if !p.proven() {
		return health.RouteProof{}, releaseapply.ErrRouteNotProven
	}
	return health.RouteProof{Release: exp.Release, Component: exp.Component, DeploymentUID: exp.DeploymentUID,
		ServiceUID: exp.ServiceUID, RouteDigest: exp.RouteDigest}, nil
}

// deliverForHealth writes the release of snapshot to a new environment and returns its
// operator, with routes as its route prover.
func deliverForHealth(t *testing.T, prefix string, server bool, routes releaseapply.RouteProver) (*sequenceEnv, *sequenceOperator) {
	t.Helper()
	return deliverSnapshotForHealth(t, prefix, func(ns, image string) []byte { return healthSnapshot(t, ns, image, prefix+".apps.kind.test", server) }, routes)
}

// deliverForHealthAt is deliverForHealth for a server of host.
func deliverForHealthAt(t *testing.T, prefix, host string, routes releaseapply.RouteProver) (*sequenceEnv, *sequenceOperator) {
	t.Helper()
	return deliverSnapshotForHealth(t, prefix, func(ns, image string) []byte { return healthSnapshot(t, ns, image, host, true) }, routes)
}

// deliverSnapshotForHealth writes the release of the snapshot snapshot makes to a new
// environment and returns its operator, with routes as its route prover.
func deliverSnapshotForHealth(t *testing.T, prefix string, snapshot func(ns, image string) []byte, routes releaseapply.RouteProver) (*sequenceEnv, *sequenceOperator) {
	t.Helper()
	e := newSequenceEnv(t, prefix)
	raw := snapshot(e.ns, e.params.Image)
	releases := adminDyn.Resource(environmentReleases).Namespace(e.ns)
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": loopruntimev1.GroupVersion.String(), "kind": "EnvironmentRelease",
		"metadata": map[string]any{"namespace": e.ns, "name": releaseName},
		"spec": map[string]any{
			"identity": map[string]any{"tenantID": e.identity.TenantID, "projectID": e.identity.ProjectID, "environmentUID": e.identity.EnvironmentUID},
			"epoch":    int64(1), "revision": int64(1), "snapshot": raw,
		},
	}}
	if _, err := releases.Create(context.Background(), obj, metav1.CreateOptions{}); err != nil {
		t.Fatalf("the EnvironmentRelease: %v", err)
	}
	o, err := newSequenceOperator(operatorCfg, e.env, e.ns)
	if err != nil {
		t.Fatal(err)
	}
	if routes != nil {
		o.applier.Routes = routes
	}
	return e, o
}

// reconcileUntil runs the operator's passes, each when the one before asked for it, until
// done holds for the release or within passes; it returns the release last read.
func reconcileUntil(t *testing.T, o *sequenceOperator, within time.Duration, done func(*loopruntimev1.EnvironmentRelease) bool) *loopruntimev1.EnvironmentRelease {
	t.Helper()
	ctx := context.Background()
	key := types.NamespacedName{Namespace: o.ns, Name: releaseName}
	deadline := time.Now().Add(within)
	release := &loopruntimev1.EnvironmentRelease{}
	for {
		res, err := o.rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		if err != nil {
			t.Logf("reconcile: %v", err)
		}
		if err := o.reader.Get(ctx, client.ObjectKey{Namespace: o.ns, Name: releaseName}, release); err != nil {
			t.Fatal(err)
		}
		if done(release) {
			return release
		}
		if time.Now().After(deadline) {
			t.Fatalf("after %s: status %+v", within, release.Status)
		}
		wait := res.RequeueAfter
		if wait == 0 || err != nil {
			wait = 200 * time.Millisecond
		}
		time.Sleep(wait)
	}
}

func readyIn(r *loopruntimev1.EnvironmentRelease) bool {
	c := meta.FindStatusCondition(r.Status.Conditions, loopruntimev1.TypeReady)
	return c != nil && c.Status == metav1.ConditionTrue && c.ObservedGeneration == r.Generation
}

// A worker's release becomes Ready in a cell once the cluster runs its replica: the operator
// reads what the cluster's controllers and kubelet report, and records the component Ready
// for the intent's revision.
func TestAWorkersReleaseBecomesReadyInTheCell(t *testing.T) {
	_, o := deliverForHealth(t, "health-worker", false, nil)
	release := reconcileUntil(t, o, 3*time.Minute, readyIn)
	if len(release.Status.Components) != 1 {
		t.Fatalf("status.components %+v, want app alone", release.Status.Components)
	}
	c := release.Status.Components[0]
	if c.Name != "app" || c.State != loopruntimev1.ComponentReady || c.Role != string(health.RoleWorkerReplicas) || c.Revision != 1 {
		t.Fatalf("component %+v, want app Ready as %s for revision 1", c, health.RoleWorkerReplicas)
	}
}

// A server's release in a cell is not Ready while its route is not proven, its replica and
// endpoints ready all the same, and becomes Ready once the route is proven.
func TestAServersReleaseIsReadyInTheCellOnlyOnceItsRouteIsProven(t *testing.T) {
	proven := false
	_, o := deliverForHealth(t, "health-server", true, kindProver{proven: func() bool { return proven }})
	// Everything but the route: the component waits on RouteNotProven alone.
	release := reconcileUntil(t, o, 3*time.Minute, func(r *loopruntimev1.EnvironmentRelease) bool {
		return len(r.Status.Components) == 1 && r.Status.Components[0].Reason == string(health.ReasonRouteNotProven)
	})
	if readyIn(release) {
		t.Fatalf("Ready with the route not proven: %+v", release.Status)
	}
	proven = true
	release = reconcileUntil(t, o, time.Minute, readyIn)
	if c := release.Status.Components[0]; c.State != loopruntimev1.ComponentReady || c.Role != string(health.RoleServerDirect) {
		t.Fatalf("component %+v, want Ready as %s", c, health.RoleServerDirect)
	}
}

// A server's route is proven by the cell's routers themselves: the release is Ready only once
// every Traefik pod answers the server's host from its instance, as its revision Middleware
// names it. While another environment's route takes the host first, answering from an
// instance of its own, the route is not proven and the release is not Ready.
func TestAServersRouteIsProvenByTheCellsRouters(t *testing.T) {
	ctx := context.Background()
	// The operator's own identity, as the cell's release operator asks the routers.
	kube, err := kubernetes.NewForConfig(operatorCfg)
	if err != nil {
		t.Fatal(err)
	}
	probe := routes.Prober{Kube: kube, Namespace: routerNamespace, Selector: routerSelector, Config: operatorCfg, Port: "8443", Consecutive: 3}
	const prefix = "health-routers"
	host := prefix + "-" + runID + ".apps.kind.test"
	// The other route: a backend in a namespace of its own, behind a revision Middleware of
	// revision 99, ahead of the release's route for the same host.
	other := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "misroute-" + runID, Labels: map[string]string{runLabel: runID}}}
	if err := admin.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), other) })
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: other.Name, Name: "misroute", Labels: map[string]string{"misroute": "yes"}},
		Spec: corev1.PodSpec{TerminationGracePeriodSeconds: new(int64), Containers: []corev1.Container{{
			Name: "app", Image: backendImage(t), ImagePullPolicy: corev1.PullNever, Args: []string{"-listen=0.0.0.0:8080"},
			Ports: []corev1.ContainerPort{{ContainerPort: 8080}},
		}}},
	}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: other.Name, Name: "misroute"},
		Spec: corev1.ServiceSpec{Selector: map[string]string{"misroute": "yes"}, Ports: []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8080)}}}}
	middleware := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
		"metadata": map[string]any{"name": "misroute-revision", "namespace": other.Name},
		"spec":     map[string]any{"headers": map[string]any{"customResponseHeaders": map[string]any{celldelivery.RevisionHeader: "99"}}},
	}}
	misroute := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
		"metadata": map[string]any{"name": "misroute", "namespace": other.Name},
		"spec": map[string]any{"entryPoints": []any{"websecure"}, "routes": []any{map[string]any{
			"kind": "Rule", "match": "Host(`" + host + "`)", "priority": int64(1000),
			"middlewares": []any{map[string]any{"name": "misroute-revision"}},
			"services":    []any{map[string]any{"name": "misroute", "port": int64(80)}},
		}}},
	}}
	for _, o := range []client.Object{pod, svc, middleware, misroute} {
		if err := admin.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	misrouted := routes.Served{Namespace: other.Name, Hosts: []string{host}, Revision: 99}
	holds := func() error { return probe.Serves(ctx, misrouted) }
	deadline := time.Now().Add(3 * time.Minute)
	for err := holds(); err != nil; err = holds() {
		if time.Now().After(deadline) {
			t.Fatalf("the routers never served the other route: %v", err)
		}
		time.Sleep(2 * time.Second)
	}
	_, o := deliverForHealthAt(t, prefix, host, releaseapply.RouterProver{Routers: probe})
	release := reconcileUntil(t, o, 3*time.Minute, func(r *loopruntimev1.EnvironmentRelease) bool {
		return len(r.Status.Components) == 1 && r.Status.Components[0].Reason == string(health.ReasonRouteNotProven)
	})
	if readyIn(release) {
		t.Fatalf("Ready while another route answers the host: %+v", release.Status)
	}
	// The release waited on the other route, which still takes the host.
	if err := holds(); err != nil {
		t.Fatalf("the other route no longer takes the host, so it proves nothing: %v", err)
	}
	if err := admin.Delete(ctx, misroute); err != nil {
		t.Fatal(err)
	}
	release = reconcileUntil(t, o, 2*time.Minute, readyIn)
	if c := release.Status.Components[0]; c.State != loopruntimev1.ComponentReady || c.Role != string(health.RoleServerDirect) {
		t.Fatalf("component %+v, want Ready as %s", c, health.RoleServerDirect)
	}
}
