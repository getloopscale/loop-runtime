// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celldelivery_test

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
)

func deploymentWithReplicas(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": name}, "spec": map[string]any{"replicas": int64(1)},
	}}
}

func liveManagedBy(entries ...metav1.ManagedFieldsEntry) *appsv1.Deployment {
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", ManagedFields: entries}}
}

var (
	appliedReplicas = metav1.ManagedFieldsEntry{Manager: "loop-runtime-cell-objects", Operation: metav1.ManagedFieldsOperationApply,
		FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:replicas":{},"f:template":{}}}`)}}
	scaledReplicas = metav1.ManagedFieldsEntry{Manager: "kube-controller-manager", Operation: metav1.ManagedFieldsOperationUpdate, Subresource: "scale",
		FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:replicas":{}}}`)}}
	// createdReplicas is the entry of the CREATE of a root (scalebounds.Chain.CreateRoot), a
	// write of the operator under its attempt's manager.
	createdReplicas = metav1.ManagedFieldsEntry{Manager: barrier.FieldManager(1, "attempt"), Operation: metav1.ManagedFieldsOperationUpdate,
		FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:replicas":{},"f:template":{}}}`)}}
	statusOnly = metav1.ManagedFieldsEntry{Manager: "kube-controller-manager", Operation: metav1.ManagedFieldsOperationUpdate, Subresource: "status",
		FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:status":{"f:replicas":{}}}`)}}
)

// The apply of an autoscaled Deployment declares its replicas until another writer set them
// through an update, the HPA through /scale; from then on the field is that writer's, with a
// ScaledObject in the revision or without one (the HPA of a candidate being given up).
func TestTheReplicasOfAnAutoscaledDeploymentGoToTheWriterThatScaledIt(t *testing.T) {
	scaled := map[string]string{"web": "web"}
	cases := map[string]struct {
		root, name string
		live       *appsv1.Deployment
		declares   bool
	}{
		"created by the apply":               {"web", "web", nil, true},
		"replicas the apply owns alone":      {"web", "web", liveManagedBy(appliedReplicas, statusOnly), true},
		"replicas the HPA wrote":             {"web", "web", liveManagedBy(appliedReplicas, scaledReplicas), false},
		"a Deployment without ScaledObject":  {"jobs", "jobs", liveManagedBy(appliedReplicas), true},
		"another Deployment of the workload": {"web", "other", liveManagedBy(appliedReplicas), true},
		// The HPA of a candidate being given up: the restore leaves them, as the guard does.
		"a Deployment without ScaledObject the HPA scaled": {"jobs", "jobs", liveManagedBy(appliedReplicas, scaledReplicas), false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			obj := deploymentWithReplicas(c.name)
			celldelivery.LeaveReplicasToTheAutoscaler(obj, c.root, scaled, c.live)
			_, declares, _ := unstructured.NestedInt64(obj.Object, "spec", "replicas")
			if declares != c.declares {
				t.Fatalf("the apply declares spec.replicas: %v, want %v", declares, c.declares)
			}
		})
	}
}

// An apply of a scaled Deployment that declares no replicas, as the render of every scaled
// workload, keeps the ones the live Deployment holds until the autoscaler writes them: those
// the CREATE of the root set, at zero while the environment is paused, which the operator's own
// write owns and the next apply takes over. It leaves them to the autoscaler once it wrote them.
func TestAnApplyWithoutReplicasKeepsTheOnesTheRootWasCreatedWith(t *testing.T) {
	scaled := map[string]string{"web": "web"}
	zero := int32(0)
	cases := map[string]struct {
		live *appsv1.Deployment
		want int64
		kept bool
	}{
		"created paused by the operator": {liveManagedBy(createdReplicas), 0, true},
		"handed back to the apply":       {liveManagedBy(appliedReplicas), 0, true},
		"scaled by the HPA since":        {liveManagedBy(createdReplicas, scaledReplicas), 0, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			c.live.Spec.Replicas = &zero
			obj := deploymentWithReplicas("web")
			unstructured.RemoveNestedField(obj.Object, "spec", "replicas")
			celldelivery.LeaveReplicasToTheAutoscaler(obj, "web", scaled, c.live)
			got, kept, _ := unstructured.NestedInt64(obj.Object, "spec", "replicas")
			if kept != c.kept || (kept && got != c.want) {
				t.Fatalf("the apply declares replicas %d (%v), want %d (%v)", got, kept, c.want, c.kept)
			}
		})
	}
}

// ScaledDeployments names the Deployment each workload's ScaledObject scales.
func TestScaledDeploymentsNamesTheTargetOfEachScaledObject(t *testing.T) {
	snap := celldelivery.Snapshot{
		Roots: []celldelivery.SnapshotRoot{{Name: "web", Unit: "workload"}, {Name: "jobs", Unit: "workload"}},
		Objects: []celldelivery.SnapshotObject{
			{Root: "web", Manifest: map[string]any{"apiVersion": "keda.sh/v1alpha1", "kind": "ScaledObject", "metadata": map[string]any{"name": "web-scaledobject"},
				"spec": map[string]any{"scaleTargetRef": map[string]any{"name": "web"}}}},
			{Root: "jobs", Manifest: map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": "jobs"}}},
		},
	}
	got := snap.ScaledDeployments()
	if len(got) != 1 || got["web"] != "web" {
		t.Fatalf("ScaledDeployments: %v, want web scaled by its ScaledObject only", got)
	}
}
