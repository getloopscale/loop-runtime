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

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/health"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// The certification of a release in a cell: the Deployment, ReplicaSet and EndpointSlice
// controllers and the kubelet are the cluster's own, so what the operator reads is what a cell
// shows. The route proof (B27) is a prover of the test here; the cell's prover is its own
// test.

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
			celldelivery.SnapshotObject{Root: "app-routes", Manifest: map[string]any{
				"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
				"metadata": map[string]any{"name": "app", "namespace": ns},
				"spec": map[string]any{"entryPoints": []any{"websecure"}, "routes": []any{map[string]any{
					"kind": "Rule", "match": "Host(`" + host + "`)", "priority": int64(10),
					"services": []any{map[string]any{"name": "app", "port": int64(80)}},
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
	e := newSequenceEnv(t, prefix)
	raw := healthSnapshot(t, e.ns, e.params.Image, prefix+".apps.kind.test", server)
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
