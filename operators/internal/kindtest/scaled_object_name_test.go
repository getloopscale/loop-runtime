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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
// label value holds 63 characters. The API refuses scaling whose ScaledObject name would be
// longer (scaling.CheckScaledObjectName, manifests.MaxScaledObjectName); this test pins that
// limit to the KEDA the cell runs. A name of 63 characters is reconciled: KEDA reports it
// ready and makes its HPA. A name of 64 is refused by KEDA's admission webhook, and no HPA is
// made for it. The namespace has no environment label, so
// only KEDA judges the ScaledObjects, not the guards of the cell operator.
func TestKEDAReconcilesScaledObjectNamesUpToSixtyThreeCharacters(t *testing.T) {
	ctx := context.Background()
	ns, err := unheldNamespace(ctx, "soname", "")
	if err != nil {
		t.Fatal(err)
	}
	scaledObject := func(name, target string) *unstructured.Unstructured {
		dep := backendDeployment(t, ns, target, 1)
		dep.Spec.Template.Spec.Containers[0].Resources.Requests = corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("16Mi"),
		}
		if err := admin.Create(ctx, dep); err != nil {
			t.Fatal(err)
		}
		so := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
			"scaleTargetRef":  map[string]any{"name": target},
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
	hpaOf := func(name string) (bool, error) {
		err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "keda-hpa-" + name}, &autoscalingv2.HorizontalPodAutoscaler{})
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return err == nil, err
	}

	fits := strings.Repeat("a", 63)
	if err := admin.Create(ctx, scaledObject(fits, "fits")); err != nil {
		t.Fatalf("create a ScaledObject named with 63 characters: %v", err)
	}
	// KEDA makes the HPA inside its reconcile and writes Ready after it, so both are awaited.
	eventually(t, "KEDA makes the HPA of a ScaledObject named with 63 characters and reports it ready", 2*time.Minute, func() bool {
		made, err := hpaOf(fits)
		if err != nil {
			t.Fatal(err)
		}
		status, _ := readyCondition(t, ns, fits)
		return made && status == "True"
	})

	// KEDA 2.21.2's admission webhook refuses a longer name with the same limit
	// (apis/keda/v1alpha1/scaledobject_webhook.go, verifyName): it is never stored.
	tooLong := strings.Repeat("b", 64)
	err = admin.Create(ctx, scaledObject(tooLong, "long"))
	if err == nil || !strings.Contains(err.Error(), "must be no more than 63 characters") {
		t.Fatalf("create a ScaledObject named with 64 characters: %v, want KEDA's 63 character refusal", err)
	}
	if made, err := hpaOf(tooLong); err != nil || made {
		t.Errorf("KEDA made the HPA of a ScaledObject named with 64 characters (err %v)", err)
	}
}
