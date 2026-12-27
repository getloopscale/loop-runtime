// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// imageSnapshot is a snapshot of one server, as the API's renderer writes it: component root
// web, its workload root web-workload whose content is the image digest, and the workload's
// Deployment and Service under their base name web, running that image.
func imageSnapshot(t *testing.T, namespace, digest string) []byte {
	t.Helper()
	labels := map[string]any{"app": "web"}
	one := int64(1)
	b, err := celldelivery.EncodeSnapshot(celldelivery.Snapshot{
		SchemaVersion: celldelivery.SnapshotSchemaVersion,
		Roots: []celldelivery.SnapshotRoot{
			{Name: "web", Unit: loopruntimev1.OwnershipUnitComponent, Content: strings.Repeat("c", 64), RefersTo: []string{}},
			{Name: "web-routes", Unit: loopruntimev1.OwnershipUnitRoutes, Content: strings.Repeat("d", 64), RefersTo: []string{"web-workload"}},
			{Name: "web-workload", Unit: loopruntimev1.OwnershipUnitWorkload, Content: digest, RefersTo: []string{"web"},
				Role: celldelivery.RoleServer, MinReplicas: &one, Delivery: celldelivery.DeliveryDirect,
				DirectReason: celldelivery.DirectEnvironment},
		},
		Objects: []celldelivery.SnapshotObject{
			{Root: "web-routes", Manifest: map[string]any{
				"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
				"metadata": map[string]any{"name": "web", "namespace": namespace},
				"spec": map[string]any{"entryPoints": []any{"websecure"}, "routes": []any{map[string]any{
					"kind": "Rule", "match": "Host(`web.apps.example.com`)", "priority": int64(10),
					"services": []any{map[string]any{"name": "web", "port": int64(8080)}}}}},
			}},
			{Root: "web-workload", Manifest: map[string]any{
				"apiVersion": "apps/v1", "kind": "Deployment",
				"metadata": map[string]any{"name": "web", "namespace": namespace},
				"spec": map[string]any{
					"replicas": int64(1),
					"selector": map[string]any{"matchLabels": labels},
					"template": map[string]any{
						"metadata": map[string]any{"labels": labels},
						"spec": map[string]any{"containers": []any{map[string]any{
							"name": "web", "image": "registry.example/web@sha256:" + digest}}},
					},
				},
			}},
			{Root: "web-workload", Manifest: map[string]any{
				"apiVersion": "v1", "kind": "Service",
				"metadata": map[string]any{"name": "web", "namespace": namespace},
				"spec":     map[string]any{"selector": labels, "ports": []any{map[string]any{"port": int64(8080), "targetPort": int64(8080)}}},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := celldelivery.ParseSnapshot(b); err != nil {
		t.Fatalf("the snapshot of image %s: %v", digest, err)
	}
	return b
}

// deploymentsByRoot returns the Deployments of the namespace by the name of the root that
// controls them.
func deploymentsByRoot(t *testing.T, namespace string) map[string]appsv1.Deployment {
	t.Helper()
	var list appsv1.DeploymentList
	if err := admin.List(context.Background(), &list, client.InNamespace(namespace)); err != nil {
		t.Fatal(err)
	}
	out := map[string]appsv1.Deployment{}
	for _, d := range list.Items {
		ref := metav1.GetControllerOfNoCopy(&d)
		if ref == nil || ref.Kind != "OwnershipRoot" {
			t.Fatalf("Deployment %s has controller %+v, want an OwnershipRoot", d.Name, ref)
		}
		if _, dup := out[ref.Name]; dup {
			t.Fatalf("root %s controls two Deployments", ref.Name)
		}
		out[ref.Name] = d
	}
	return out
}

// intended reads the release with the intent the reconciler takes from its spec before the
// effects, which certify the revision's health against it.
func intended(t *testing.T, key types.NamespacedName) *loopruntimev1.EnvironmentRelease {
	t.Helper()
	r := read(t, key)
	intent, err := releaseapply.IntentOf(r)
	if err != nil {
		t.Fatal(err)
	}
	r.Status.Intent = &intent
	return r
}

// A revision that changes a workload is prepared beside the confirmed one: its Deployment
// runs under a name of its own, controlled by the revision's root, and the confirmed
// Deployment keeps its image and its controller until the promotion (#1505).
func TestAChangedWorkloadIsPreparedBesideTheConfirmedOne(t *testing.T) {
	imageA, imageB := strings.Repeat("a", 64), strings.Repeat("b", 64)
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return imageSnapshot(t, ns, imageA) }})
	ctx, env := context.Background(), releaseapply.Environment(f.release)
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	if _, err := f.applier.Apply(ctx, intended(t, key)); err != nil {
		t.Fatalf("the pass of revision 1: %v", err)
	}
	if err := f.roots.Confirm(ctx, env, f.applier.Generation, 1); err != nil {
		t.Fatalf("confirm revision 1: %v", err)
	}
	confirmed, ok := deploymentsByRoot(t, f.release.Namespace)["web-workload-r1"]
	if !ok {
		t.Fatal("revision 1 runs no Deployment under web-workload-r1")
	}

	f.deliver(t, 2, imageSnapshot(t, f.release.Namespace, imageB))
	if _, err := f.applier.Apply(ctx, intended(t, key)); err != nil {
		t.Fatalf("the pass of revision 2: %v", err)
	}
	if r := read(t, key); stalled(r) {
		t.Fatalf("revision 2 stalled: %+v", r.Status.Conditions)
	}
	rec := f.record(t)
	if rec.Candidate != 2 || rec.Snapshots[2]["web-workload"] != "web-workload-r2" || rec.Snapshots[2]["web"] != "web-r1" {
		t.Fatalf("record candidate %d with snapshot %v, want revision 2 under web-workload-r2, reusing web-r1", rec.Candidate, rec.Snapshots[2])
	}
	byRoot := deploymentsByRoot(t, f.release.Namespace)
	if len(byRoot) != 2 {
		t.Fatalf("the namespace runs %d Deployments, want the confirmed one and the candidate", len(byRoot))
	}
	kept := byRoot["web-workload-r1"]
	if kept.UID != confirmed.UID || kept.Name != confirmed.Name {
		t.Fatalf("the confirmed Deployment is %s (%s), want %s (%s) kept", kept.Name, kept.UID, confirmed.Name, confirmed.UID)
	}
	if got := kept.Spec.Template.Spec.Containers[0].Image; !strings.HasSuffix(got, imageA) {
		t.Fatalf("the confirmed Deployment runs %s, want image A until the promotion", got)
	}
	candidate, ok := byRoot["web-workload-r2"]
	if !ok {
		t.Fatal("revision 2 runs no Deployment under web-workload-r2")
	}
	if got := candidate.Spec.Template.Spec.Containers[0].Image; !strings.HasSuffix(got, imageB) {
		t.Fatalf("the candidate Deployment runs %s, want image B", got)
	}
	if candidate.Name == kept.Name {
		t.Fatalf("the candidate and the confirmed Deployment share the name %s", kept.Name)
	}
	// The stable route still leads to the confirmed instance's Service: preparing a revision
	// moves no traffic.
	if got := stableBackend(t, f.release.Namespace); got != kept.Name {
		t.Fatalf("the stable route leads to Service %s while revision 2 is prepared, want the confirmed %s", got, kept.Name)
	}
	// Each instance's Service selects only its own pods.
	for root, d := range byRoot {
		svc := &corev1.Service{}
		if err := admin.Get(ctx, client.ObjectKey{Namespace: f.release.Namespace, Name: d.Name}, svc); err != nil {
			t.Fatalf("the Service of the instance of %s: %v", root, err)
		}
		want := d.Spec.Template.Labels[celldelivery.InstanceLabel]
		if want == "" || svc.Spec.Selector[celldelivery.InstanceLabel] != want || d.Spec.Selector.MatchLabels[celldelivery.InstanceLabel] != want {
			t.Fatalf("instance of %s: pods %q, Deployment selector %v, Service selector %v, want all on one instance", root, want, d.Spec.Selector.MatchLabels, svc.Spec.Selector)
		}
	}
}

// stalled reports whether the release's current generation is Stalled.
func stalled(r *loopruntimev1.EnvironmentRelease) bool {
	for _, c := range r.Status.Conditions {
		if c.Type == loopruntimev1.TypeStalled && c.Status == metav1.ConditionTrue && c.ObservedGeneration == r.Generation {
			return true
		}
	}
	return false
}

// stableBackend is the Service the namespace's one IngressRoute leads to.
func stableBackend(t *testing.T, namespace string) string {
	t.Helper()
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "IngressRouteList"})
	if err := admin.List(context.Background(), &list, client.InNamespace(namespace)); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("the namespace holds %d IngressRoutes, want 1", len(list.Items))
	}
	routes, _, _ := unstructured.NestedSlice(list.Items[0].Object, "spec", "routes")
	services, _, _ := unstructured.NestedSlice(routes[0].(map[string]any), "services")
	name, _ := services[0].(map[string]any)["name"].(string)
	return name
}
