// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"strings"
	"testing"
	"time"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
)

// readyCondition returns the status and message of the Ready condition KEDA wrote on the
// ScaledObject, empty when it wrote none yet.
func readyCondition(t *testing.T, ns, name string) (status, message string) {
	t.Helper()
	so := &unstructured.Unstructured{}
	so.SetGroupVersionKind(scalebounds.ScaledObjectGVK)
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, so); err != nil {
		t.Fatal(err)
	}
	conditions, _, _ := unstructured.NestedSlice(so.Object, "status", "conditions")
	for _, c := range conditions {
		m, _ := c.(map[string]any)
		if m["type"] == "Ready" {
			status, _ = m["status"].(string)
			message, _ = m["message"].(string)
		}
	}
	return status, message
}

// KEDA copies the name of a ScaledObject into the label scaledobject.keda.sh/name, and a
// label value holds 63 characters. The API refuses autoscaling for an app whose
// ScaledObject name would be longer (scaling.CheckScaledObjectName, manifests.MaxScaledObjectName);
// this test pins that limit to the KEDA the cell runs. A name of 63 characters is reconciled
// and gets its HPA; a name of 64 is stored, KEDA fails to label it and reports the
// ScaledObject not ready, and no HPA is made for it. The namespace has no environment label,
// so only KEDA judges the ScaledObjects, not the guards of the cell operator.
func TestKEDAReconcilesScaledObjectNamesUpToSixtyThreeCharacters(t *testing.T) {
	ctx := context.Background()
	ns, err := unheldNamespace(ctx, "soname", "")
	if err != nil {
		t.Fatal(err)
	}
	dep := backendDeployment(t, ns, "web", 1)
	dep.Spec.Template.Spec.Containers[0].Resources.Requests = corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("16Mi"),
	}
	if err := admin.Create(ctx, dep); err != nil {
		t.Fatal(err)
	}
	scaledObject := func(name string) *unstructured.Unstructured {
		so := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
			"scaleTargetRef":  map[string]any{"name": "web"},
			"minReplicaCount": int64(1), "maxReplicaCount": int64(2),
			"triggers": []any{map[string]any{
				"type": "cpu", "metricType": "Utilization", "metadata": map[string]any{"value": "50"},
			}},
		}}}
		so.SetGroupVersionKind(scalebounds.ScaledObjectGVK)
		so.SetNamespace(ns)
		so.SetName(name)
		return so
	}
	fits := strings.Repeat("a", 63)
	tooLong := strings.Repeat("b", 64)
	// Two ScaledObjects for one workload would trip KEDA's verifyScaledObjects; the second
	// is created only after the first is deleted.
	if err := admin.Create(ctx, scaledObject(fits)); err != nil {
		t.Fatalf("create a ScaledObject named with 63 characters: %v", err)
	}
	eventually(t, "KEDA makes the HPA of a ScaledObject named with 63 characters", 2*time.Minute, func() bool {
		hpa := &autoscalingv2.HorizontalPodAutoscaler{}
		return admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "keda-hpa-" + fits}, hpa) == nil
	})
	if status, message := readyCondition(t, ns, fits); status != "True" {
		t.Fatalf("Ready of the 63 character ScaledObject = %q (%s), want True", status, message)
	}
	if err := admin.Delete(ctx, scaledObject(fits)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the 63 character ScaledObject and its HPA are gone", 2*time.Minute, func() bool {
		so := scaledObject(fits)
		hpa := &autoscalingv2.HorizontalPodAutoscaler{}
		return admin.Get(ctx, client.ObjectKeyFromObject(so), so) != nil &&
			admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "keda-hpa-" + fits}, hpa) != nil
	})

	if err := admin.Create(ctx, scaledObject(tooLong)); err != nil {
		t.Fatalf("create a ScaledObject named with 64 characters: %v", err)
	}
	// KEDA writes Ready only after its reconcile ran, so the absence of the HPA is read
	// after that signal, not after a wait.
	eventually(t, "KEDA reports the 64 character ScaledObject not ready", 2*time.Minute, func() bool {
		status, _ := readyCondition(t, ns, tooLong)
		return status == "False"
	})
	if _, message := readyCondition(t, ns, tooLong); !strings.Contains(message, "scaledObjectName label") {
		t.Errorf("Ready message of the 64 character ScaledObject = %q, want the label failure", message)
	}
	hpas := &autoscalingv2.HorizontalPodAutoscalerList{}
	if err := admin.List(ctx, hpas, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	if len(hpas.Items) != 0 {
		t.Errorf("KEDA made %d HPAs for a ScaledObject named with 64 characters", len(hpas.Items))
	}
}
