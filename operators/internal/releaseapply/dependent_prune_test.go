// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
)

// The prune of a shared root's dependents (#1710, formal/delivery/DependentDelete.tla): a
// candidate writes every object of its own under a root it shares with the confirmed
// revision, deletes there what it does not declare, and the restore of an abandoned candidate
// deletes what only the candidate put there.

var (
	scaledObjects = schema.GroupVersionResource{Group: "keda.sh", Version: "v1alpha1", Resource: "scaledobjects"}
	middlewares   = schema.GroupVersionResource{Group: "traefik.io", Version: "v1alpha1", Resource: "middlewares"}
)

// workloadExtra is an object a revision of the shared workload root may hold beside its
// Deployment.
type workloadExtra string

const (
	extraPDB          workloadExtra = "pdb"
	extraScaledObject workloadExtra = "scaledobject"
	extraMiddleware   workloadExtra = "middleware"
)

// sharedSnapshot is scaledSnapshot, whose workload content leaves the extras out, with the
// extras on the workload root.
func sharedSnapshot(t *testing.T, namespace string, replicas int64, extras ...workloadExtra) []byte {
	t.Helper()
	labels := map[string]any{"app": "web"}
	objects := []celldelivery.SnapshotObject{{Root: "web-workload", Manifest: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "web", "namespace": namespace},
		"spec": map[string]any{
			"replicas": replicas,
			"selector": map[string]any{"matchLabels": labels},
			"template": map[string]any{
				"metadata": map[string]any{"labels": labels},
				"spec": map[string]any{"containers": []any{map[string]any{
					"name": "web", "image": "registry.example/web@sha256:" + scaleContent}}},
			},
		},
	}}}
	for _, e := range extras {
		var m map[string]any
		switch e {
		case extraPDB:
			m = map[string]any{"apiVersion": "policy/v1", "kind": "PodDisruptionBudget",
				"metadata": map[string]any{"name": "web", "namespace": namespace},
				"spec":     map[string]any{"minAvailable": int64(1), "selector": map[string]any{"matchLabels": labels}}}
		case extraScaledObject:
			m = map[string]any{"apiVersion": "keda.sh/v1alpha1", "kind": "ScaledObject",
				"metadata": map[string]any{"name": "web-scaledobject", "namespace": namespace},
				"spec": map[string]any{"scaleTargetRef": map[string]any{"name": "web"}, "minReplicaCount": replicas, "maxReplicaCount": int64(8),
					"triggers": []any{map[string]any{"type": "cpu", "metricType": "Utilization", "metadata": map[string]any{"value": "70"}}}}}
		case extraMiddleware:
			m = map[string]any{"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
				"metadata": map[string]any{"name": "web-revision", "namespace": namespace},
				"spec":     map[string]any{"headers": map[string]any{"customResponseHeaders": map[string]any{celldelivery.RevisionHeader: ""}}}}
		default:
			t.Fatalf("no workload extra %q", e)
		}
		objects = append(objects, celldelivery.SnapshotObject{Root: "web-workload", Manifest: m})
	}
	b, err := celldelivery.EncodeSnapshot(celldelivery.Snapshot{
		SchemaVersion: celldelivery.SnapshotSchemaVersion,
		Roots: []celldelivery.SnapshotRoot{
			{Name: "web", Unit: loopruntimev1.OwnershipUnitComponent, Content: strings.Repeat("c", 64), RefersTo: []string{}},
			{Name: "web-workload", Unit: loopruntimev1.OwnershipUnitWorkload, Content: scaleContent, RefersTo: []string{"web"},
				Role: celldelivery.RoleServer, MinReplicas: &replicas, Delivery: celldelivery.DeliveryDirect,
				DirectReason: celldelivery.DirectEnvironment},
		},
		Objects: objects,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := celldelivery.ParseSnapshot(b); err != nil {
		t.Fatalf("the snapshot with %d replicas and %v: %v", replicas, extras, err)
	}
	return b
}

// dependent reads the shared workload root's object of gvr named name (its snapshot name), or
// nil when there is none.
func (f *effectsFixture) dependent(t *testing.T, gvr schema.GroupVersionResource, name string) *unstructured.Unstructured {
	t.Helper()
	live := celldelivery.InstanceName(name, workloadRoot)
	if gvr == scaledObjects {
		// The cell names a ScaledObject after its Deployment's instance.
		live = scalebounds.ScaledObjectName(celldelivery.InstanceName("web", workloadRoot))
	}
	obj, err := f.applier.Dynamic.Resource(gvr).Namespace(f.release.Namespace).Get(context.Background(), live, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return obj
}

// collect does what the garbage collector does once a foreground deletion's dependents are
// gone: it takes the foregroundDeletion finalizer off. The test API server runs no garbage
// collector, so a foreground DELETE leaves the object terminating until then.
func (f *effectsFixture) collect(t *testing.T, gvr schema.GroupVersionResource, name string) {
	t.Helper()
	obj := f.dependent(t, gvr, name)
	if obj == nil {
		t.Fatalf("no %s %s to collect", gvr.Resource, name)
	}
	if obj.GetDeletionTimestamp() == nil || !slices.Contains(obj.GetFinalizers(), metav1.FinalizerDeleteDependents) {
		t.Fatalf("%s %s is not in a foreground deletion: deletion %v, finalizers %v", gvr.Resource, name, obj.GetDeletionTimestamp(), obj.GetFinalizers())
	}
	obj.SetFinalizers(slices.DeleteFunc(obj.GetFinalizers(), func(s string) bool { return s == metav1.FinalizerDeleteDependents }))
	if err := admin.Update(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
}

// condemned is what the environment's barrier record holds condemned.
func (f *effectsFixture) condemned(t *testing.T) map[string]barrier.Condemned {
	t.Helper()
	rec, err := f.writes.Get(context.Background(), releaseapply.Environment(f.release))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]barrier.Condemned{}
	for _, c := range rec.Condemned {
		out[c.Resource+"/"+c.Name] = c
	}
	return out
}

// A candidate that adds a PodDisruptionBudget under the workload root it shares with the
// confirmed revision writes it, with its replicas, in its own pass. Giving it up deletes the
// PodDisruptionBudget before the record drops the candidate: the first call deletes it and
// fails transiently, the next writes the confirmed objects again and abandons.
func TestTheRestoreDeletesWhatOnlyTheCandidatePutOnASharedRoot(t *testing.T) {
	f := sharedFixture(t, 2, faults{})
	ctx := context.Background()
	f.confirmFirst(t)
	f.deliver(t, 2, sharedSnapshot(t, f.release.Namespace, 3, extraPDB))
	f.pass(t, "the pass of revision 2")
	if got := f.replicas(t); got != 3 || !f.pdb(t) {
		t.Fatalf("the candidate runs %d replicas with a PodDisruptionBudget %v on the shared root, want its own 3 and one", got, f.pdb(t))
	}
	err := f.applier.Abandon(ctx, read(t, f.key()), 2)
	if !errors.Is(err, releaseapply.ErrDependentsLeaving) {
		t.Fatalf("the first abandon of revision 2 = %v, want ErrDependentsLeaving", err)
	}
	if f.pdb(t) {
		t.Fatal("the restore left the candidate's PodDisruptionBudget on the shared root")
	}
	if rec := f.record(t); rec.Candidate != 2 {
		t.Fatalf("the record dropped candidate %d while its dependents were leaving, want 2", rec.Candidate)
	}
	if err := f.applier.Abandon(ctx, read(t, f.key()), 2); err != nil {
		t.Fatalf("abandon revision 2 once its PodDisruptionBudget is gone: %v", err)
	}
	if rec := f.record(t); rec.Confirmed != 1 || rec.Candidate != 0 {
		t.Fatalf("after the abandon the record confirms %d with candidate %d, want 1 and none", rec.Confirmed, rec.Candidate)
	}
	if got := f.replicas(t); got != 2 || f.pdb(t) {
		t.Fatalf("after revision 2 is abandoned the shared root runs %d replicas with a PodDisruptionBudget %v, want revision 1's 2 and none", got, f.pdb(t))
	}
	if c := f.condemned(t); len(c) != 0 {
		t.Fatalf("the record still condemns %v once the abandon ended", c)
	}
}

// A candidate that moves an autoscaled workload to fixed replicas, on the workload root it
// shares with the confirmed revision, deletes the confirmed revision's ScaledObject in the
// foreground, so its HPA goes before it, and certifies only on a pass after it is gone: the
// pass that deleted it requeues, and one while it terminates writes nothing.
func TestACandidateDeletesTheScaledObjectItDropsBeforeItCertifies(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return sharedSnapshot(t, ns, 2, extraScaledObject) }})
	ctx := context.Background()
	f.confirmFirst(t)
	if f.dependent(t, scaledObjects, "web-scaledobject") == nil {
		t.Fatal("revision 1 runs no ScaledObject")
	}
	f.deliver(t, 2, sharedSnapshot(t, f.release.Namespace, 3))
	res, err := f.applier.Apply(ctx, intended(t, f.key()))
	if err != nil || res.RequeueAfter == 0 {
		t.Fatalf("the pass that deletes the ScaledObject = %+v, %v; want a requeue", res, err)
	}
	so := f.dependent(t, scaledObjects, "web-scaledobject")
	if so == nil || so.GetDeletionTimestamp() == nil {
		t.Fatalf("after the pass of revision 2 the ScaledObject is %v, want terminating in the foreground", so)
	}
	if c := f.condemned(t)["scaledobjects/"+so.GetName()]; c.UID != so.GetUID() || !c.Foreground {
		t.Fatalf("the record condemns %+v, want the ScaledObject's UID %s in the foreground", c, so.GetUID())
	}
	if by := f.record(t).Roots[workloadRoot].WrittenBy(); by != 1 {
		t.Fatalf("the pass that deleted the ScaledObject recorded revision %d's write of the shared root, want revision 1's still: it goes on to certify", by)
	}
	// While it terminates, a pass writes nothing and certifies nothing.
	res, err = f.applier.Apply(ctx, intended(t, f.key()))
	if err != nil || res.RequeueAfter == 0 {
		t.Fatalf("a pass while the ScaledObject terminates = %+v, %v; want a requeue", res, err)
	}
	f.collect(t, scaledObjects, "web-scaledobject")
	f.pass(t, "the pass of revision 2 once the ScaledObject is gone")
	if f.dependent(t, scaledObjects, "web-scaledobject") != nil {
		t.Fatal("the ScaledObject is still there")
	}
	if got := f.replicas(t); got != 3 {
		t.Fatalf("revision 2 runs %d replicas, want its fixed 3", got)
	}
	if c := f.condemned(t); len(c) != 0 {
		t.Fatalf("the record still condemns %v once the ScaledObject is gone", c)
	}
}

// A confirmed revision that drops the ScaledObject has it deleted by the pass after Confirm
// too: Confirm writes the candidate's objects of the shared root and deletes there what it
// does not declare.
func TestAConfirmationDeletesWhatTheRevisionDropsOnASharedRoot(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return sharedSnapshot(t, ns, 2, extraPDB) }})
	ctx := context.Background()
	f.confirmFirst(t)
	f.deliver(t, 2, sharedSnapshot(t, f.release.Namespace, 3))
	res, err := f.applier.Apply(ctx, intended(t, f.key()))
	if err != nil || res.RequeueAfter == 0 {
		t.Fatalf("the pass that deletes the PodDisruptionBudget = %+v, %v; want a requeue", res, err)
	}
	if f.pdb(t) {
		t.Fatal("the candidate kept the confirmed revision's PodDisruptionBudget it drops")
	}
	if err := f.applier.Confirm(ctx, read(t, f.key()), 2); err != nil {
		t.Fatalf("confirm revision 2: %v", err)
	}
	if rec := f.record(t); rec.Confirmed != 2 || rec.Candidate != 0 {
		t.Fatalf("after the Confirm the record confirms %d with candidate %d, want 2 and none", rec.Confirmed, rec.Candidate)
	}
	if got := f.replicas(t); got != 3 || f.pdb(t) {
		t.Fatalf("after its confirmation revision 2 runs %d replicas with a PodDisruptionBudget %v, want its own 3 and none", got, f.pdb(t))
	}
}

// A dependent an older leader condemned and never deleted is deleted by the next pass of the
// new one before any write: the apply keeps no condemned UID, so the pass finishes the
// deletion first, and the object the revision declares under that name is written again,
// with a new UID.
func TestANewLeaderFinishesADeletionAnOlderOneCondemned(t *testing.T) {
	f := sharedFixture(t, 2, faults{})
	ctx := context.Background()
	f.confirmFirst(t)
	f.deliver(t, 2, sharedSnapshot(t, f.release.Namespace, 3, extraPDB))
	f.pass(t, "the pass of revision 2")
	env := releaseapply.Environment(f.release)
	rec, err := f.writes.Get(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	pdb, err := f.applier.Dynamic.Resource(schema.GroupVersionResource{Group: "policy", Version: "v1", Resource: "poddisruptionbudgets"}).
		Namespace(f.release.Namespace).Get(ctx, celldelivery.InstanceName("web", workloadRoot), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	root, ok := controllerOf(pdb)
	if !ok {
		t.Fatal("the PodDisruptionBudget has no controller root")
	}
	// The old leader condemns it, on its generation, and stops before the DELETE.
	if err := f.writes.Condemn(ctx, env, rec.Generation, barrier.Condemned{Group: "policy", Version: "v1", Resource: "poddisruptionbudgets",
		Namespace: pdb.GetNamespace(), Name: pdb.GetName(), UID: pdb.GetUID(), Owner: root}); err != nil {
		t.Fatal(err)
	}
	f.applier = f.leader(f.applier.Generation + 1)
	res, err := f.applier.Apply(ctx, intended(t, f.key()))
	if err != nil {
		t.Fatalf("the first pass of the new leader: %v", err)
	}
	if got := f.dependent(t, schema.GroupVersionResource{Group: "policy", Version: "v1", Resource: "poddisruptionbudgets"}, "web"); got != nil && got.GetUID() == pdb.GetUID() {
		t.Fatalf("the new leader's pass (%+v) kept the PodDisruptionBudget an older leader condemned", res)
	}
	f.pass(t, "the next pass of the new leader")
	got := f.dependent(t, schema.GroupVersionResource{Group: "policy", Version: "v1", Resource: "poddisruptionbudgets"}, "web")
	if got == nil || got.GetUID() == pdb.GetUID() {
		t.Fatalf("after the new leader's passes the PodDisruptionBudget is %v, want revision 2's written again under a new UID", got)
	}
	if c := f.condemned(t); len(c) != 0 {
		t.Fatalf("the record still condemns %v", c)
	}
}

// The prune holds an object of Traefik's group a candidate drops under a shared root: a
// route the routers serve may still lead through it (GRoutersFirst). The candidate certifies
// with it there, and the restore of the candidate deletes one only the candidate put there.
func TestACandidateHoldsTheRouterObjectItDropsOnASharedRoot(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return sharedSnapshot(t, ns, 2, extraMiddleware) }})
	ctx := context.Background()
	f.confirmFirst(t)
	f.deliver(t, 2, sharedSnapshot(t, f.release.Namespace, 3))
	f.pass(t, "the pass of revision 2")
	if mw := f.dependent(t, middlewares, "web-revision"); mw == nil || mw.GetDeletionTimestamp() != nil {
		t.Fatalf("the candidate's pass deleted the Middleware a served route may lead through: %v", mw)
	}
	if got := f.replicas(t); got != 3 {
		t.Fatalf("revision 2 runs %d replicas, want 3", got)
	}
	if err := f.applier.Abandon(ctx, read(t, f.key()), 2); err != nil {
		t.Fatalf("abandon revision 2: %v", err)
	}
	if f.dependent(t, middlewares, "web-revision") == nil {
		t.Fatal("the restore deleted the confirmed revision's Middleware")
	}

	g := sharedFixture(t, 2, faults{})
	g.confirmFirst(t)
	g.deliver(t, 2, sharedSnapshot(t, g.release.Namespace, 3, extraMiddleware))
	g.pass(t, "the pass of revision 2 that adds a Middleware")
	if g.dependent(t, middlewares, "web-revision") == nil {
		t.Fatal("the candidate did not write its Middleware")
	}
	if err := g.applier.Abandon(ctx, read(t, g.key()), 2); !errors.Is(err, releaseapply.ErrDependentsLeaving) {
		t.Fatalf("the first abandon = %v, want ErrDependentsLeaving", err)
	}
	if g.dependent(t, middlewares, "web-revision") != nil {
		t.Fatal("the restore left the Middleware only the candidate put on the shared root")
	}
	if err := g.applier.Abandon(ctx, read(t, g.key()), 2); err != nil {
		t.Fatalf("abandon revision 2 again: %v", err)
	}
}

// controllerOf is the UID of the root obj names as its controller.
func controllerOf(obj client.Object) (uid types.UID, ok bool) {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Controller != nil && *ref.Controller && ref.Kind == "OwnershipRoot" {
			return ref.UID, true
		}
	}
	return "", false
}

var interceptorRoutes = schema.GroupVersionResource{Group: "http.keda.sh", Version: "v1beta1", Resource: "interceptorroutes"}

// routedSnapshot is sharedSnapshot's workload with a Service web, and a routes root
// web-routes of the same content in every revision, which holds a Middleware and, when
// interceptor, the InterceptorRoute of HTTP at zero that leads to the Service.
func routedSnapshot(t *testing.T, namespace string, replicas int64, interceptor bool) []byte {
	t.Helper()
	snap, err := celldelivery.ParseSnapshot(sharedSnapshot(t, namespace, replicas))
	if err != nil {
		t.Fatal(err)
	}
	snap.Objects = append(snap.Objects, celldelivery.SnapshotObject{Root: "web-workload", Manifest: map[string]any{
		"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"name": "web", "namespace": namespace},
		"spec": map[string]any{"ports": []any{map[string]any{"port": int64(8080)}}, "selector": map[string]any{"app": "web"}},
	}}, celldelivery.SnapshotObject{Root: "web-routes", Manifest: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware", "metadata": map[string]any{"name": "web-headers", "namespace": namespace},
		"spec": map[string]any{"headers": map[string]any{"customResponseHeaders": map[string]any{"X-Frame-Options": "DENY"}}},
	}})
	if interceptor {
		snap.Objects = append(snap.Objects, celldelivery.SnapshotObject{Root: "web-routes", Manifest: map[string]any{
			"apiVersion": "http.keda.sh/v1beta1", "kind": "InterceptorRoute", "metadata": map[string]any{"name": "web", "namespace": namespace},
			"spec": map[string]any{"scalingMetric": map[string]any{"concurrency": map[string]any{"targetValue": int64(100)}},
				"target": map[string]any{"port": int64(8080), "service": "web"}},
		}})
	}
	snap.Roots = append(snap.Roots, celldelivery.SnapshotRoot{Name: "web-routes", Unit: loopruntimev1.OwnershipUnitRoutes,
		Content: strings.Repeat("d", 64), RefersTo: []string{"web-workload"}})
	slices.SortFunc(snap.Roots, func(a, b celldelivery.SnapshotRoot) int { return strings.Compare(a.Name, b.Name) })
	// In the canonical order: root, apiVersion, kind, name.
	key := func(o celldelivery.SnapshotObject) string {
		return strings.Join([]string{o.Root, o.Manifest["apiVersion"].(string), o.Manifest["kind"].(string),
			o.Manifest["metadata"].(map[string]any)["name"].(string)}, "\x00")
	}
	slices.SortFunc(snap.Objects, func(a, b celldelivery.SnapshotObject) int { return strings.Compare(key(a), key(b)) })
	b, err := celldelivery.EncodeSnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := celldelivery.ParseSnapshot(b); err != nil {
		t.Fatalf("the routed snapshot: %v", err)
	}
	return b
}

// interceptorRoute reads the namespace's one InterceptorRoute, or nil when there is none.
func (f *effectsFixture) interceptorRoute(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	list, err := f.applier.Dynamic.Resource(interceptorRoutes).Namespace(f.release.Namespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	switch len(list.Items) {
	case 0:
		return nil
	case 1:
		return &list.Items[0]
	}
	t.Fatalf("%d InterceptorRoutes, want at most one", len(list.Items))
	return nil
}

// The prune leaves an InterceptorRoute alone: HTTP at zero removes it only once every router
// serves the Service again (ApplyDesign.tla GDropAfterRoute), through the barrier's fenced
// DELETE (barrier.Writer.Delete), as here once a revision that drops it has run.
func TestThePruneLeavesAnInterceptorRouteToHTTPAtZero(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return routedSnapshot(t, ns, 2, true) }})
	ctx := context.Background()
	f.confirmFirst(t)
	added := f.interceptorRoute(t)
	if added == nil {
		t.Fatal("revision 1 wrote no InterceptorRoute")
	}
	f.deliver(t, 2, routedSnapshot(t, f.release.Namespace, 3, false))
	f.pass(t, "the pass of revision 2, which drops the InterceptorRoute")
	if got := f.replicas(t); got != 3 {
		t.Fatalf("revision 2 runs %d replicas, want 3: the routes root it shares did not run its pass", got)
	}
	ir := f.interceptorRoute(t)
	if ir == nil || ir.GetUID() != added.GetUID() || ir.GetDeletionTimestamp() != nil {
		t.Fatalf("after the pass of revision 2 the InterceptorRoute is %v, want revision 1's, left to HTTP at zero", ir)
	}
	root, ok := controllerOf(ir)
	if !ok {
		t.Fatal("the InterceptorRoute has no controller root")
	}
	w := &barrier.Writer{Client: f.applier.Client, Dynamic: f.applier.Dynamic, Record: f.writes,
		Environment: releaseapply.Environment(f.release), Generation: f.applier.Generation}
	gone, err := w.Delete(ctx, ir, root)
	if err != nil || !gone {
		t.Fatalf("HTTP at zero's DELETE of the InterceptorRoute = %v, %v; want it gone", gone, err)
	}
	if f.interceptorRoute(t) != nil {
		t.Fatal("the InterceptorRoute is still there")
	}
	if c := f.condemned(t); len(c) != 0 {
		t.Fatalf("the record still condemns %v once the InterceptorRoute is gone", c)
	}
	f.pass(t, "a pass of revision 2 once the InterceptorRoute is gone")
}

// A dependent of the confirmed revision an older leader condemned, for the candidate's pass
// that dropped it, and never deleted is deleted by the restore of the new leader before it
// writes the confirmed objects again: the apply keeps no condemned UID, so a restore that did
// not finish the deletion first would fail on it on every call.
func TestARestoreFinishesADeletionAnOlderLeaderCondemned(t *testing.T) {
	var refuseDelete atomic.Bool
	f := effectsFor(t, faults{
		snapshot: func(ns string) []byte { return sharedSnapshot(t, ns, 2, extraPDB) },
		refuse: func(req *http.Request) error {
			if refuseDelete.Load() && req.Method == http.MethodDelete && strings.Contains(req.URL.Path, "/poddisruptionbudgets") {
				return errors.New("the old leader stopped before its DELETE")
			}
			return nil
		},
	})
	ctx := context.Background()
	f.confirmFirst(t)
	pdbs := schema.GroupVersionResource{Group: "policy", Version: "v1", Resource: "poddisruptionbudgets"}
	pdb := f.dependent(t, pdbs, "web")
	if pdb == nil {
		t.Fatal("revision 1 runs no PodDisruptionBudget")
	}
	// The old leader's pass of revision 2 condemns the PodDisruptionBudget revision 2 drops
	// and stops before its DELETE.
	f.deliver(t, 2, sharedSnapshot(t, f.release.Namespace, 3))
	refuseDelete.Store(true)
	if _, err := f.applier.Apply(ctx, intended(t, f.key())); err == nil {
		t.Fatal("the old leader's pass went on past the DELETE it could not send")
	}
	refuseDelete.Store(false)
	if c := f.condemned(t)["poddisruptionbudgets/"+pdb.GetName()]; c.UID != pdb.GetUID() {
		t.Fatalf("the record condemns %+v, want the PodDisruptionBudget's UID %s", c, pdb.GetUID())
	}
	if rec := f.record(t); rec.Candidate != 2 {
		t.Fatalf("the record's candidate is %d, want 2", rec.Candidate)
	}
	// The new leader settles the candidate before any pass of its own.
	f.applier = f.leader(f.applier.Generation + 1)
	var abandonErr error
	for range 3 {
		if abandonErr = f.applier.Abandon(ctx, read(t, f.key()), 2); abandonErr == nil {
			break
		}
		if !errors.Is(abandonErr, releaseapply.ErrDependentsLeaving) {
			t.Fatalf("an abandon of revision 2 by the new leader: %v, want ErrDependentsLeaving or nothing", abandonErr)
		}
	}
	if abandonErr != nil {
		t.Fatalf("the new leader never abandoned revision 2: %v", abandonErr)
	}
	got := f.dependent(t, pdbs, "web")
	if got == nil || got.GetUID() == pdb.GetUID() {
		t.Fatalf("after the restore the PodDisruptionBudget is %v, want revision 1's written again under a new UID", got)
	}
	if rec := f.record(t); rec.Confirmed != 1 || rec.Candidate != 0 {
		t.Fatalf("after the abandon the record confirms %d with candidate %d, want 1 and none", rec.Confirmed, rec.Candidate)
	}
}

// A confirmation, and the confirmed revision's passes after it, keep the revision Middleware
// the revision dropped under the workload root it shares with the revision before: a router
// may still serve that revision's route through it, and the routes that drop it are ones the
// probe cannot prove, so the Middleware goes with its root (GHoldRouterObjects).
func TestAConfirmationHoldsTheRouterObjectTheRevisionDrops(t *testing.T) {
	image := strings.Repeat("a", 64)
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return servedSnapshot(t, ns, image) }})
	f.applier.RouteConvergence = &heldRoutes{serves: 1}
	ctx := context.Background()
	f.confirmFirst(t)
	if f.dependent(t, middlewares, "web-revision") == nil {
		t.Fatal("revision 1 runs no revision Middleware")
	}
	f.deliver(t, 2, imageSnapshot(t, f.release.Namespace, image))
	f.pass(t, "the pass of revision 2, which drops the Middleware")
	if err := f.applier.Confirm(ctx, read(t, f.key()), 2); err != nil {
		t.Fatalf("confirm revision 2: %v", err)
	}
	if mw := f.dependent(t, middlewares, "web-revision"); mw == nil || mw.GetDeletionTimestamp() != nil {
		t.Fatalf("after the confirmation the Middleware is %v, want it there: a route the routers serve may lead through it", mw)
	}
	f.pass(t, "the pass of the confirmed revision 2")
	if mw := f.dependent(t, middlewares, "web-revision"); mw == nil || mw.GetDeletionTimestamp() != nil {
		t.Fatalf("after the confirmed revision's pass the Middleware is %v, want it there: a route the routers serve may lead through it", mw)
	}
}

// Revision 2 drops the Middleware revision 1 had, and its confirmation holds it. Giving up
// revision 3, which never had it either, leaves it there: the restore deletes only the
// router objects the candidate put on the shared roots, and a route of revision 1 the
// routers still serve may lead through this one.
func TestARestoreLeavesTheRouterObjectsOfAnOlderRevision(t *testing.T) {
	image := strings.Repeat("a", 64)
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return servedSnapshot(t, ns, image) }})
	f.applier.RouteConvergence = &heldRoutes{serves: 1}
	ctx := context.Background()
	f.confirmFirst(t)
	f.deliver(t, 2, imageSnapshot(t, f.release.Namespace, image))
	f.pass(t, "the pass of revision 2, which drops the Middleware")
	if err := f.applier.Confirm(ctx, read(t, f.key()), 2); err != nil {
		t.Fatalf("confirm revision 2: %v", err)
	}
	f.deliver(t, 3, imageSnapshot(t, f.release.Namespace, image))
	f.pass(t, "the pass of revision 3")
	var err error
	for i := 0; i < 3; i++ {
		if err = f.applier.Abandon(ctx, read(t, f.key()), 3); !errors.Is(err, releaseapply.ErrDependentsLeaving) {
			break
		}
	}
	if err != nil {
		t.Fatalf("abandon revision 3: %v", err)
	}
	if mw := f.dependent(t, middlewares, "web-revision"); mw == nil || mw.GetDeletionTimestamp() != nil {
		t.Fatalf("after the restore of revision 2 the Middleware is %v, want it there: a route of revision 1 may lead through it", mw)
	}
}

// An older leader condemned the PodDisruptionBudget revision 2 declares, and a finalizer keeps
// it terminating once its DELETE goes. The new leader's pass waits for the deletion to end,
// with no error, rather than meet the condemned UID in its apply; once it is gone, the pass
// writes revision 2's again under a new UID.
func TestAPassWaitsForACondemnedObjectItsRevisionDeclares(t *testing.T) {
	pdbs := schema.GroupVersionResource{Group: "policy", Version: "v1", Resource: "poddisruptionbudgets"}
	f := sharedFixture(t, 2, faults{})
	ctx := context.Background()
	f.confirmFirst(t)
	f.deliver(t, 2, sharedSnapshot(t, f.release.Namespace, 3, extraPDB))
	f.pass(t, "the pass of revision 2")
	pdb := f.dependent(t, pdbs, "web")
	if pdb == nil {
		t.Fatal("revision 2 runs no PodDisruptionBudget")
	}
	pdb.SetFinalizers([]string{"releaseapply-test.runtime.getloopscale.com/keep"})
	if err := admin.Update(ctx, pdb); err != nil {
		t.Fatal(err)
	}
	pdb = f.dependent(t, pdbs, "web")
	root, ok := controllerOf(pdb)
	if !ok {
		t.Fatal("the PodDisruptionBudget has no controller root")
	}
	env := releaseapply.Environment(f.release)
	rec, err := f.writes.Get(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.writes.Condemn(ctx, env, rec.Generation, barrier.Condemned{Group: "policy", Version: "v1", Resource: "poddisruptionbudgets",
		Namespace: pdb.GetNamespace(), Name: pdb.GetName(), UID: pdb.GetUID(), Owner: root}); err != nil {
		t.Fatal(err)
	}
	f.applier = f.leader(f.applier.Generation + 1)
	res, err := f.applier.Apply(ctx, intended(t, f.key()))
	if err != nil || res.RequeueAfter == 0 {
		t.Fatalf("the new leader's pass while the condemned PodDisruptionBudget terminates = %+v, %v; want a requeue and no error", res, err)
	}
	kept := f.dependent(t, pdbs, "web")
	if kept == nil || kept.GetDeletionTimestamp() == nil {
		t.Fatalf("after the pass the PodDisruptionBudget is %v, want terminating", kept)
	}
	kept.SetFinalizers(nil)
	if err := admin.Update(ctx, kept); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if res, err = f.applier.Apply(ctx, intended(t, f.key())); err != nil {
			t.Fatalf("a pass once the PodDisruptionBudget is gone: %v", err)
		}
		if res.RequeueAfter == 0 {
			break
		}
	}
	if got := f.dependent(t, pdbs, "web"); got == nil || got.GetUID() == pdb.GetUID() {
		t.Fatalf("revision 2 runs PodDisruptionBudget %v, want a new one", got)
	}
}

// Another owner takes the PodDisruptionBudget over between the prune's listing and its
// DELETE. The DELETE, conditional on the listing's resourceVersion, removes nothing; the
// finish on a fresh read releases the condemnation; and the pass stalls on an object it no
// longer owns rather than certify around it.
func TestAPruneLeavesAnObjectTakenOverBeforeItsDelete(t *testing.T) {
	pdbs := schema.GroupVersionResource{Group: "policy", Version: "v1", Resource: "poddisruptionbudgets"}
	var f *effectsFixture
	var armed, moved atomic.Bool
	f = effectsFor(t, faults{snapshot: func(ns string) []byte { return sharedSnapshot(t, ns, 2, extraPDB) }, refuse: func(req *http.Request) error {
		if !armed.Load() || req.Method != http.MethodDelete || !strings.Contains(req.URL.Path, "/poddisruptionbudgets/") || moved.Swap(true) {
			return nil
		}
		// The takeover lands first: the DELETE goes out on the listing's read.
		obj := f.dependent(t, pdbs, "web")
		obj.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: types.UID("other-owner"), Controller: ptrTo(true)}})
		if err := admin.Update(context.Background(), obj); err != nil {
			t.Errorf("take the PodDisruptionBudget over: %v", err)
		}
		return nil
	}})
	f.confirmFirst(t)
	before := f.dependent(t, pdbs, "web")
	if before == nil {
		t.Fatal("revision 1 runs no PodDisruptionBudget")
	}
	f.deliver(t, 2, sharedSnapshot(t, f.release.Namespace, 3))
	armed.Store(true)
	if _, err := f.applier.Apply(context.Background(), intended(t, f.key())); err != nil {
		t.Fatalf("the pass whose prune meets the takeover: %v", err)
	}
	armed.Store(false)
	if !moved.Load() {
		t.Fatal("the prune sent no DELETE of the PodDisruptionBudget")
	}
	if got := f.dependent(t, pdbs, "web"); got == nil || got.GetUID() != before.GetUID() {
		t.Fatalf("after the prune the PodDisruptionBudget is %v, want the one another owner took, untouched", got)
	}
	if c := f.condemned(t); len(c) != 0 {
		t.Fatalf("the record still condemns %v, want the taken object released", c)
	}
	stalledWith(t, f, releaseapply.ReasonObjectNotOwned)
}
