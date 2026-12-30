// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

const (
	// heldLabel marks the router replica whose provider the test holds.
	heldLabel = "kindtest.runtime.getloopscale.com/held-router"
	// websecurePort is the websecure entry point's container port on a router pod
	// (infra/helm/traefik/values.yaml).
	websecurePort = "8443"
	// promotionDeadline is the RouteDeadline of the test's operator.
	promotionDeadline = 20 * time.Second
)

// promotionSnapshot is a server as the API renders it, one replica of the backend: its stable
// route to host on websecure ends with the workload's revision Middleware. content is the
// workload's content: a new one is a new instance.
func promotionSnapshot(t *testing.T, ns, host, content string) []byte {
	t.Helper()
	return routedSnapshot(t, ns, host, content, strings.Repeat("d", 64))
}

// routedSnapshot is promotionSnapshot whose routes root has content routesContent: a new one
// is a new routes root, whose IngressRoute the cell writes beside the old root's.
func routedSnapshot(t *testing.T, ns, host, content, routesContent string) []byte {
	t.Helper()
	labels := map[string]any{"app": "web"}
	one := int64(1)
	b, err := celldelivery.EncodeSnapshot(celldelivery.Snapshot{
		SchemaVersion: celldelivery.SnapshotSchemaVersion,
		Roots: []celldelivery.SnapshotRoot{
			{Name: "web", Unit: loopruntimev1.OwnershipUnitComponent, Content: strings.Repeat("c", 64), RefersTo: []string{}},
			{Name: "web-routes", Unit: loopruntimev1.OwnershipUnitRoutes, Content: routesContent, RefersTo: []string{"web-workload"}},
			{Name: "web-workload", Unit: loopruntimev1.OwnershipUnitWorkload, Content: content, RefersTo: []string{"web"},
				Role: celldelivery.RoleServer, MinReplicas: &one, Delivery: celldelivery.DeliveryDirect, DirectReason: celldelivery.DirectEnvironment},
		},
		Objects: []celldelivery.SnapshotObject{
			{Root: "web-routes", Manifest: map[string]any{
				"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
				"metadata": map[string]any{"name": "web", "namespace": ns},
				"spec": map[string]any{"entryPoints": []any{"websecure"}, "routes": []any{map[string]any{
					"kind": "Rule", "match": "Host(`" + host + "`)", "priority": int64(10),
					"middlewares": []any{map[string]any{"name": "web-revision", "namespace": ns}},
					"services":    []any{map[string]any{"name": "web", "port": int64(80)}}}}},
			}},
			{Root: "web-workload", Manifest: map[string]any{
				"apiVersion": "apps/v1", "kind": "Deployment",
				"metadata": map[string]any{"name": "web", "namespace": ns},
				"spec": map[string]any{
					"replicas": int64(1),
					"selector": map[string]any{"matchLabels": labels},
					"template": map[string]any{
						"metadata": map[string]any{"labels": labels},
						"spec": map[string]any{
							"terminationGracePeriodSeconds": int64(0),
							"containers": []any{map[string]any{
								"name": "app", "image": backendImage(t), "imagePullPolicy": "Never",
								"args":      []any{"-listen=0.0.0.0:8080"},
								"ports":     []any{map[string]any{"name": "http", "containerPort": int64(8080)}},
								"resources": map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "16Mi"}},
							}},
						},
					},
				},
			}},
			{Root: "web-workload", Manifest: map[string]any{
				"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
				"metadata": map[string]any{"name": "web-revision", "namespace": ns},
				"spec":     map[string]any{"headers": map[string]any{"customResponseHeaders": map[string]any{celldelivery.RevisionHeader: ""}}},
			}},
			{Root: "web-workload", Manifest: map[string]any{
				"apiVersion": "v1", "kind": "Service",
				"metadata": map[string]any{"name": "web", "namespace": ns},
				"spec":     map[string]any{"selector": labels, "ports": []any{map[string]any{"name": "http", "port": int64(80), "targetPort": int64(8080)}}},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := celldelivery.ParseSnapshot(b); err != nil {
		t.Fatalf("the snapshot of %s: %v", content, err)
	}
	return b
}

// promotionOperator is the production reconciler and applier, with the cell's route probe.
type promotionOperator struct {
	ns  string
	rec *releaseapply.Reconciler
	rs  *roots.Store
	c   client.Client
	env string
}

func newPromotionOperator(t *testing.T, e *sequenceEnv) *promotionOperator {
	t.Helper()
	c := operatorClient(t)
	d, err := dynamic.NewForConfig(operatorCfg)
	if err != nil {
		t.Fatal(err)
	}
	disco, err := discovery.NewDiscoveryClientForConfig(operatorCfg)
	if err != nil {
		t.Fatal(err)
	}
	kube, err := kubernetes.NewForConfig(operatorCfg)
	if err != nil {
		t.Fatal(err)
	}
	rs := &roots.Store{Writes: writes()}
	applier := &releaseapply.Applier{Client: c, Dynamic: d, Reader: c, Writes: writes(), Roots: rs, Generation: 1, Operator: operatorSubject()[0],
		Dependents: &barrier.Verifier{Client: c, Discovery: disco, Dynamic: d},
		RouteConvergence: routes.Prober{Kube: kube, Config: operatorCfg, Namespace: routerNamespace, Selector: routerSelector,
			Port: websecurePort, Consecutive: 3},
		RouteDeadline: promotionDeadline, Events: events.NewFakeRecorder(100)}
	rec, err := releaseapply.New(releaseapply.Reconciler{Client: c, Reader: c, Effects: applier, Events: applier.Events})
	if err != nil {
		t.Fatal(err)
	}
	return &promotionOperator{ns: e.ns, rec: rec, rs: rs, c: c, env: e.env}
}

// pass is one pass of the reconciler.
func (o *promotionOperator) pass(t *testing.T) reconcile.Result {
	t.Helper()
	res, err := o.rec.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: o.ns, Name: releaseName}})
	if err != nil {
		t.Fatalf("a pass of the reconciler: %v", err)
	}
	return res
}

// prepare runs passes until one applies every object of revision rev and asks for nothing more,
// then confirms it, as the API's decision does.
func (o *promotionOperator) prepare(t *testing.T, rev int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		res := o.pass(t)
		r := o.record(t)
		// Every object of the revision is written once its components are certified: a pass
		// records their health only after the last write, and asks to read it again, so the
		// result of the pass cannot tell.
		if _, prepared := r.Snapshots[rev]; prepared && r.Candidate == rev && o.certified(t, rev) {
			break
		}
		if time.Now().After(deadline) {
			release := &loopruntimev1.EnvironmentRelease{}
			if err := o.c.Get(context.Background(), client.ObjectKey{Namespace: o.ns, Name: releaseName}, release); err != nil {
				t.Fatal(err)
			}
			t.Fatalf("revision %d is not prepared after two minutes (the last pass asked for %+v): %+v\nthe release's status: %+v", rev, res, r, release.Status)
		}
		time.Sleep(time.Second)
	}
	if err := o.rs.Confirm(context.Background(), o.env, 1, rev); err != nil {
		t.Fatalf("confirm revision %d: %v", rev, err)
	}
}

// confirmationPasses bounds the passes a confirmation takes before the stable route leads to
// the confirmed instance: the one that restates the record on the status and asks for the
// next at once (Settle's publishRevisions, RequeueAfter nextStep), then the one that applies
// the route. One more is slack for a conflict with the operator's own status write.
const confirmationPasses = 3

// passConfirmed runs the passes a confirmation of revision rev takes, as the controller's
// requeues do: a pass that only restates the record holds every other effect and asks for the
// next pass at once (#1766), and a pass after applies the stable route to rev's instance. It
// fails if a pass that leaves the route behind asks for no next pass, or if the route does
// not lead to rev's instance within confirmationPasses passes.
func (o *promotionOperator) passConfirmed(t *testing.T, rev int64) {
	t.Helper()
	for i := 1; i <= confirmationPasses; i++ {
		res := o.pass(t)
		if o.routeLeadsTo(t, rev) {
			return
		}
		if res.RequeueAfter <= 0 {
			t.Fatalf("pass %d after the confirmation of revision %d left the stable route behind and asked for no next pass (%+v): the controller would wait for an event", i, rev, res)
		}
	}
	t.Fatalf("revision %d confirmed: the stable route did not converge within %d passes to its instance", rev, confirmationPasses)
}

// routeLeadsTo is whether an IngressRoute of the namespace leads to the Service of revision
// rev's instance.
func (o *promotionOperator) routeLeadsTo(t *testing.T, rev int64) bool {
	t.Helper()
	svc := ""
	for name, root := range o.record(t).Roots {
		if strings.HasPrefix(name, "web-workload") && root.Revision == rev {
			svc = celldelivery.InstanceName("web", name)
		}
	}
	if svc == "" {
		t.Fatalf("the record holds no workload root of revision %d", rev)
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "IngressRouteList"})
	if err := o.c.List(context.Background(), list, client.InNamespace(o.ns)); err != nil {
		t.Fatal(err)
	}
	for _, ir := range list.Items {
		rs, _, _ := unstructured.NestedSlice(ir.Object, "spec", "routes")
		for _, r := range rs {
			svcs, _, _ := unstructured.NestedSlice(r.(map[string]any), "services")
			for _, sv := range svcs {
				if sv.(map[string]any)["name"] == svc {
					return true
				}
			}
		}
	}
	return false
}

// certified is whether the release's status holds the health of every component of revision
// rev.
func (o *promotionOperator) certified(t *testing.T, rev int64) bool {
	t.Helper()
	release := &loopruntimev1.EnvironmentRelease{}
	if err := o.c.Get(context.Background(), client.ObjectKey{Namespace: o.ns, Name: releaseName}, release); err != nil {
		t.Fatal(err)
	}
	if len(release.Status.Components) == 0 {
		return false
	}
	for _, c := range release.Status.Components {
		if c.Revision != rev {
			return false
		}
	}
	return true
}

func (o *promotionOperator) record(t *testing.T) roots.Record {
	t.Helper()
	r, err := o.rs.Get(context.Background(), o.env)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// workloadRoot is the state of the workload root of revision rev, Gone once the record no
// longer holds it.
func (o *promotionOperator) workloadRoot(t *testing.T, rev int64) roots.State {
	t.Helper()
	for name, root := range o.record(t).Roots {
		if strings.HasPrefix(name, "web-workload") && root.Revision == rev {
			return root.State
		}
	}
	return roots.StateGone
}

func (o *promotionOperator) routeCondition(t *testing.T) *metav1.Condition {
	t.Helper()
	release := &loopruntimev1.EnvironmentRelease{}
	if err := o.c.Get(context.Background(), client.ObjectKey{Namespace: o.ns, Name: releaseName}, release); err != nil {
		t.Fatal(err)
	}
	return meta.FindStatusCondition(release.Status.Conditions, loopruntimev1.TypeRouteConverged)
}

// probeOn is a probe of the router pods the selector, added to the routers', picks.
func probeOn(t *testing.T, selector string) routes.Prober {
	t.Helper()
	kube, err := kubernetes.NewForConfig(operatorCfg)
	if err != nil {
		t.Fatal(err)
	}
	return routes.Prober{Kube: kube, Config: operatorCfg, Namespace: routerNamespace, Selector: routerSelector + "," + selector,
		Port: websecurePort, Consecutive: 3}
}

// waitProbed waits until every router pod the probe picks serves route from revision rev.
func waitProbed(t *testing.T, p routes.Prober, route routes.Served, what string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for {
		err := p.Serves(context.Background(), route)
		if err == nil {
			return
		}
		if !errors.Is(err, routes.ErrNotConverged) || time.Now().After(deadline) {
			t.Fatalf("%s: %v", what, err)
		}
		time.Sleep(time.Second)
	}
}

// The trace of formal/delivery/ApplyDesign.tla without GDrainInstalled
// (apply-design-mutant-draininstalled.cfg), in a cell: revision 2 is confirmed and its route
// moves to the new instance while one router replica's provider is held, so that replica still
// sends the requests to revision 1's. The operator keeps revision 1's instance, and the release
// says RouteConverging and then, past the deadline, RouteNotConverged. Once the replica's
// provider catches up, the operator retires it. Without the probe (the mutant of
// TestMutationsAreCaught) the operator retires it while the replica still serves it.
func TestTheReplacedInstanceStaysWhileARouterLeadsToIt(t *testing.T) {
	ctx := context.Background()
	kube, err := kubernetes.NewForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	endpoint, lag := apiProxy(t)
	held := heldRouter(t, kube, endpoint)
	if _, err := kube.CoreV1().Pods(routerNamespace).Patch(ctx, held.Name, types.MergePatchType,
		[]byte(`{"metadata":{"labels":{"`+heldLabel+`":"true"}}}`), metav1.PatchOptions{}); err != nil {
		t.Fatal(err)
	}
	heldProbe, othersProbe := probeOn(t, heldLabel+"=true"), probeOn(t, "!"+heldLabel)

	e := newSequenceEnv(t, "promote")
	host := "promote-" + runID + ".example"
	o := newPromotionOperator(t, e)

	e.writeSnapshot(t, 1, promotionSnapshot(t, e.ns, host, strings.Repeat("1", 64)))
	o.prepare(t, 1)
	o.pass(t)
	waitProbed(t, heldProbe, routes.Served{Namespace: e.ns, Hosts: []string{host}, Revision: 1}, "the held router serves revision 1 before its provider stops")

	// The held replica's provider stops; revision 2's instance is prepared and confirmed, and
	// its route moves to it.
	lag.shut()
	e.writeSnapshot(t, 2, promotionSnapshot(t, e.ns, host, strings.Repeat("2", 64)))
	o.prepare(t, 2)
	o.passConfirmed(t, 2)
	waitProbed(t, othersProbe, routes.Served{Namespace: e.ns, Hosts: []string{host}, Revision: 2}, "the routers but the held one serve revision 2")

	until := time.Now().Add(promotionDeadline + 30*time.Second)
	for {
		o.pass(t)
		if st := o.workloadRoot(t, 1); st != roots.StateRetained {
			t.Fatalf("revision 1's workload root is %s while router %s still serves it, want Retained", st, held.Name)
		}
		c := o.routeCondition(t)
		if c == nil || c.Status != metav1.ConditionFalse || (c.Reason != releaseapply.ReasonRouteConverging && c.Reason != releaseapply.ReasonRouteNotConverged) {
			t.Fatalf("RouteConverged is %+v while router %s still serves revision 1, want False", c, held.Name)
		}
		if c.Reason == releaseapply.ReasonRouteNotConverged {
			break
		}
		if time.Now().After(until) {
			t.Fatalf("RouteConverged is still %s %s past the deadline of %s", c.Status, c.Reason, promotionDeadline)
		}
		time.Sleep(2 * time.Second)
	}
	// The test proves something only if the held replica still serves revision 1 now.
	waitProbed(t, heldProbe, routes.Served{Namespace: e.ns, Hosts: []string{host}, Revision: 1}, "the held router still serves revision 1 past the deadline")
	if st := o.workloadRoot(t, 1); st != roots.StateRetained {
		t.Fatalf("revision 1's workload root is %s past the deadline, want Retained", st)
	}

	// The held replica's provider catches up: revision 1's instance is retired.
	lag.reopen()
	until = time.Now().Add(3 * time.Minute)
	for o.workloadRoot(t, 1) != roots.StateGone {
		if time.Now().After(until) {
			t.Fatalf("revision 1's workload root is %s three minutes after every router could serve revision 2 (RouteConverged %+v)", o.workloadRoot(t, 1), o.routeCondition(t))
		}
		o.pass(t)
		time.Sleep(time.Second)
	}
	if c := o.routeCondition(t); c == nil || c.Status != metav1.ConditionTrue || c.Reason != releaseapply.ReasonRouteConverged {
		t.Fatalf("RouteConverged is %+v once revision 1 is retired, want True RouteConverged", c)
	}
	waitProbed(t, probeOn(t, heldLabel+"=true"), routes.Served{Namespace: e.ns, Hosts: []string{host}, Revision: 2}, "the held router serves revision 2 once its provider catches up")
}
