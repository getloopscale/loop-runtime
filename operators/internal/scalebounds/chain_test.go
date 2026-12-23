// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scalebounds_test

import (
	"context"
	"strings"
	"testing"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
)

// refusedByChain fails the test unless err is the chain webhook's refusal.
func refusedByChain(t *testing.T, what string, err error) {
	t.Helper()
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), scalebounds.ChainWebhookName) {
		t.Fatalf("%s: want the chain's refusal, got %v", what, err)
	}
}

// hpa is an HPA named name that targets the Deployment target, controlled by owner when owner
// is not nil, as KEDA creates the HPA of a ScaledObject.
func hpa(ns, name, target string, owner *unstructured.Unstructured) *autoscalingv2.HorizontalPodAutoscaler {
	one := int32(1)
	h := &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: target},
			MinReplicas:    &one, MaxReplicas: 3,
		},
	}
	if owner != nil {
		yes := true
		h.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: scalebounds.ScaledObjectGVK.GroupVersion().String(), Kind: scalebounds.ScaledObjectGVK.Kind,
			Name: owner.GetName(), UID: owner.GetUID(), Controller: &yes, BlockOwnerDeletion: &yes,
		}}
	}
	return h
}

// One chain scales a workload through every mode change: its canonical ScaledObject, changed
// in place, and the HPA KEDA derives from it. A second ScaledObject, an HPA of its own, a
// second HPA under the ScaledObject, an HPA under the derived name that the ScaledObject does
// not control, and a ScaledObject that names its HPA are refused.
func TestScaleModeChangesKeepOneControlChain(t *testing.T) {
	ns := environment(t, "onechain")
	ctx := context.Background()
	_, so := served(t, ns, "web", 2)

	second := scaledObject(ns, "web")
	second.SetName("web-extra")
	refusedByChain(t, "a second ScaledObject for deployment web", admin.Create(ctx, second))
	refusedByChain(t, "an HPA of its own for deployment web", admin.Create(ctx, hpa(ns, "web", "web", nil)))
	refusedByChain(t, "a second HPA controlled by the canonical ScaledObject, under another name",
		admin.Create(ctx, hpa(ns, "web-second", "web", so)))
	refusedByChain(t, "an HPA under the derived name that no ScaledObject controls",
		admin.Create(ctx, hpa(ns, scalebounds.HPAName("web"), "web", nil)))
	admitted(t, "the HPA KEDA derives from the canonical ScaledObject",
		admin.Create(ctx, hpa(ns, scalebounds.HPAName("web"), "web", so)))

	configure(t, ns, "web", map[string]any{"minReplicaCount": int64(1), "maxReplicaCount": int64(3)})
	named := scaledObject(ns, "web")
	if err := admin.Get(ctx, client.ObjectKeyFromObject(named), named); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(named.Object, "other-hpa", "spec", "advanced", "horizontalPodAutoscalerConfig", "name")
	refusedByChain(t, "a ScaledObject that names its HPA", admin.Update(ctx, named))
}

// The target of the chain does not move: neither the ScaledObject nor its HPA can be pointed at
// another workload of the environment, or at a kind other than a Deployment.
func TestAutoscalerTargetCannotBeRedirected(t *testing.T) {
	ns := environment(t, "redirect")
	ctx := context.Background()
	_, so := served(t, ns, "web", 2)
	served(t, ns, "api", 2)

	for _, ref := range []string{
		`{"spec":{"scaleTargetRef":{"name":"api"}}}`,
		`{"spec":{"scaleTargetRef":{"apiVersion":"argoproj.io/v1alpha1","kind":"Rollout","name":"web"}}}`,
	} {
		refusedByChain(t, "the ScaledObject redirected by "+ref,
			admin.Patch(ctx, so.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(ref))))
	}
	h := hpa(ns, scalebounds.HPAName("web"), "web", so)
	admitted(t, "the HPA KEDA derives from the canonical ScaledObject", admin.Create(ctx, h))
	refusedByChain(t, "the HPA redirected to deployment api",
		admin.Patch(ctx, h, client.RawPatch(types.MergePatchType, []byte(`{"spec":{"scaleTargetRef":{"name":"api"}}}`))))
}
