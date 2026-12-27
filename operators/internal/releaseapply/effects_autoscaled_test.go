// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
)

// scaledObjectCRD serves keda.sh/v1alpha1 ScaledObjects with no schema: KEDA does not run
// here, the effects only apply the object.
func scaledObjectCRD() *apiextensionsv1.CustomResourceDefinition {
	preserve := true
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "scaledobjects.keda.sh"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "keda.sh", Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "scaledobjects", Singular: "scaledobject", Kind: "ScaledObject", ListKind: "ScaledObjectList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1alpha1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: &preserve}},
			}},
		},
	}
}

// autoscaledSnapshot is one workload, web, whose Deployment its ScaledObject scales between 1
// and 4, rendered as the API renders an autoscaled server: the Deployment carries the floor
// as its replicas.
func autoscaledSnapshot(t *testing.T, namespace string) []byte {
	t.Helper()
	labels := map[string]any{"app": "web"}
	floor := int64(1)
	b, err := celldelivery.EncodeSnapshot(celldelivery.Snapshot{
		SchemaVersion: celldelivery.SnapshotSchemaVersion,
		Roots: []celldelivery.SnapshotRoot{{Name: "web", Unit: loopruntimev1.OwnershipUnitWorkload, Content: strings.Repeat("a", 64), RefersTo: []string{},
			Role: celldelivery.RoleServer, MinReplicas: &floor, Delivery: celldelivery.DeliveryDirect, DirectReason: celldelivery.DirectEnvironment}},
		Objects: []celldelivery.SnapshotObject{
			{Root: "web", Manifest: map[string]any{
				"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": "web", "namespace": namespace},
				"spec": map[string]any{"replicas": floor, "selector": map[string]any{"matchLabels": labels},
					"template": map[string]any{"metadata": map[string]any{"labels": labels},
						"spec": map[string]any{"containers": []any{map[string]any{"name": "app", "image": "registry.example/web@sha256:" + strings.Repeat("0", 64)}}}}}}},
			{Root: "web", Manifest: map[string]any{
				"apiVersion": "keda.sh/v1alpha1", "kind": "ScaledObject", "metadata": map[string]any{"name": "web-scaledobject", "namespace": namespace},
				"spec": map[string]any{"scaleTargetRef": map[string]any{"name": "web"}, "minReplicaCount": floor, "maxReplicaCount": int64(4),
					"triggers": []any{map[string]any{"type": "cpu", "metricType": "Utilization", "metadata": map[string]any{"value": "70"}}}}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := celldelivery.ParseSnapshot(b); err != nil {
		t.Fatalf("the fixture's snapshot: %v", err)
	}
	return b
}

// The replicas of an autoscaled Deployment belong to its autoscaler: once the HPA KEDA
// derives has scaled the Deployment up through /scale, every later pass of the release
// applies its objects again without taking the replicas back to the floor and without a
// conflict on them. A pass that declared spec.replicas would stall the release with
// FieldOwned for as long as the HPA holds the Deployment above its floor.
func TestAPassLeavesTheReplicasOfAnAutoscaledDeploymentToItsAutoscaler(t *testing.T) {
	// Through the reconciler, so the passes run under the intent it admits, as in a cell.
	f := componentOf(t, func(ns string) []byte { return autoscaledSnapshot(t, ns) }, nil)
	f.passes(t)
	ctx, ns := context.Background(), f.release.Namespace
	dep := &appsv1.Deployment{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "web"}, dep); err != nil {
		t.Fatal(err)
	}
	// The HPA controller's write of /scale, under the manager the API server records for it.
	scale := &autoscalingv1.Scale{}
	if err := admin.SubResource("scale").Get(ctx, dep, scale); err != nil {
		t.Fatal(err)
	}
	scale.Spec.Replicas = 3
	if err := admin.SubResource("scale").Update(ctx, dep, client.WithSubResourceBody(scale), client.FieldOwner("kube-controller-manager")); err != nil {
		t.Fatal(err)
	}

	if _, err := f.reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: f.key}); err != nil {
		t.Fatalf("the pass after the scale up: %v", err)
	}
	got := read(t, types.NamespacedName{Namespace: ns, Name: f.release.Name})
	if c := meta.FindStatusCondition(got.Status.Conditions, loopruntimev1.TypeStalled); c != nil && c.Status == metav1.ConditionTrue {
		t.Fatalf("the pass after the scale up stalled the release: %s: %s", c.Reason, c.Message)
	}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "web"}, dep); err != nil {
		t.Fatal(err)
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 3 {
		t.Fatalf("the pass after the scale up left the Deployment at %v replicas, want the autoscaler's 3", dep.Spec.Replicas)
	}
}

// autoscaledWorker is the worker of componentSnapshot with a ScaledObject on its Deployment,
// applied at two replicas over a floor of one.
func autoscaledWorker(t *testing.T, namespace string) []byte {
	t.Helper()
	snap, err := celldelivery.ParseSnapshot(componentSnapshot(t, namespace, false))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range snap.Objects {
		if o.Manifest["kind"] == "Deployment" {
			if err := unstructured.SetNestedField(o.Manifest, int64(2), "spec", "replicas"); err != nil {
				t.Fatal(err)
			}
		}
	}
	snap.Objects = append(snap.Objects, celldelivery.SnapshotObject{Root: "app-workload", Manifest: map[string]any{
		"apiVersion": "keda.sh/v1alpha1", "kind": "ScaledObject", "metadata": map[string]any{"name": "app-scaledobject", "namespace": namespace},
		"spec": map[string]any{"scaleTargetRef": map[string]any{"name": "app"}, "minReplicaCount": int64(1), "maxReplicaCount": int64(4),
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

// An autoscaled component is Ready at the replicas its autoscaler chose: the health read's
// dry run applies the same Deployment the pass applied, without the replicas the HPA owns,
// so it finds the template applied. A dry run of the rendered replicas would conflict with
// the HPA and keep the component at TemplateNotApplied for as long as the HPA holds it.
func TestAnAutoscaledComponentIsReadyAtTheReplicasOfItsAutoscaler(t *testing.T) {
	f := componentOf(t, func(ns string) []byte { return autoscaledWorker(t, ns) }, nil)
	f.passes(t)
	ctx, ns := context.Background(), f.release.Namespace
	dep := &appsv1.Deployment{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "app"}, dep); err != nil {
		t.Fatal(err)
	}
	scale := &autoscalingv1.Scale{}
	if err := admin.SubResource("scale").Get(ctx, dep, scale); err != nil {
		t.Fatal(err)
	}
	scale.Spec.Replicas = 1
	if err := admin.SubResource("scale").Update(ctx, dep, client.WithSubResourceBody(scale), client.FieldOwner("kube-controller-manager")); err != nil {
		t.Fatal(err)
	}
	f.rollOut(t, false)
	f.passes(t)
	cond, comp := f.ready(t)
	if cond == nil || cond.Status != metav1.ConditionTrue || comp.State != loopruntimev1.ComponentReady {
		t.Fatalf("at the autoscaler's replica, ready: Ready %+v, component %+v; want both ready", cond, comp)
	}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "app"}, dep); err != nil {
		t.Fatal(err)
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 1 {
		t.Fatalf("the Deployment is at %v replicas, want the autoscaler's 1", dep.Spec.Replicas)
	}
}
