// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celldelivery_test

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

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
	statusOnly = metav1.ManagedFieldsEntry{Manager: "kube-controller-manager", Operation: metav1.ManagedFieldsOperationUpdate, Subresource: "status",
		FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:status":{"f:replicas":{}}}`)}}
)

// The apply of an autoscaled Deployment declares its replicas until another writer set them
// through an update, the HPA through /scale; from then on the field is that writer's. A
// Deployment without a ScaledObject keeps its replicas whatever wrote them.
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
		"a Deployment without ScaledObject":  {"jobs", "jobs", liveManagedBy(appliedReplicas, scaledReplicas), true},
		"another Deployment of the workload": {"web", "other", liveManagedBy(appliedReplicas, scaledReplicas), true},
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
