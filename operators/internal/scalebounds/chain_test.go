// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scalebounds_test

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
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

// Each rule of the chain on its own: a request that breaks one field, and only that one, is
// refused.
func TestChainRefusesEachOffRuleField(t *testing.T) {
	ns := environment(t, "fields")
	ctx := context.Background()
	_, so := served(t, ns, "web", 2)
	served(t, ns, "api", 2)
	_, other := served(t, ns, "other", 2)
	derived := func(change func(h *autoscalingv2.HorizontalPodAutoscaler)) *autoscalingv2.HorizontalPodAutoscaler {
		h := hpa(ns, scalebounds.HPAName("web"), "web", so)
		change(h)
		return h
	}
	for _, c := range []struct {
		what string
		obj  client.Object
	}{
		{"an HPA controlled by the ScaledObject of another workload", derived(func(h *autoscalingv2.HorizontalPodAutoscaler) {
			h.OwnerReferences[0].Name, h.OwnerReferences[0].UID = other.GetName(), other.GetUID()
		})},
		{"an HPA controlled by an owner of another kind under the ScaledObject's name", derived(func(h *autoscalingv2.HorizontalPodAutoscaler) {
			h.OwnerReferences[0].Kind = "ScaledJob"
		})},
		{"an HPA controlled by an owner of another apiVersion under the ScaledObject's name", derived(func(h *autoscalingv2.HorizontalPodAutoscaler) {
			h.OwnerReferences[0].APIVersion = "keda.sh/v1beta1"
		})},
		{"an HPA the ScaledObject owns without controlling it", derived(func(h *autoscalingv2.HorizontalPodAutoscaler) {
			no := false
			h.OwnerReferences[0].Controller = &no
		})},
		{"an HPA of a Deployment of another apiVersion", derived(func(h *autoscalingv2.HorizontalPodAutoscaler) {
			h.Spec.ScaleTargetRef.APIVersion = "apps/v1beta2"
		})},
		{"an HPA of a StatefulSet", derived(func(h *autoscalingv2.HorizontalPodAutoscaler) {
			h.Spec.ScaleTargetRef.Kind = "StatefulSet"
		})},
		{"an HPA of its own through autoscaling/v1", &autoscalingv1.HorizontalPodAutoscaler{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web-v1"},
			Spec: autoscalingv1.HorizontalPodAutoscalerSpec{
				ScaleTargetRef: autoscalingv1.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "web"}, MaxReplicas: 3,
			},
		}},
	} {
		refusedByChain(t, c.what, admin.Create(ctx, c.obj))
	}
	for _, ref := range []string{
		`{"spec":{"scaleTargetRef":{"apiVersion":"apps/v1beta2"}}}`,
		`{"spec":{"scaleTargetRef":{"kind":"StatefulSet"}}}`,
	} {
		refusedByChain(t, "the ScaledObject changed by "+ref,
			admin.Patch(ctx, so.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(ref))))
	}
}

// KEDA copies the name of a ScaledObject into a label value, which holds 63 characters: a
// ScaledObject with a longer name is refused when it is created, with what to shorten, rather
// than left for KEDA to fail on.
func TestScaledObjectNameFitsKEDALabel(t *testing.T) {
	ns := environment(t, "longname")
	ctx := context.Background()
	fits := strings.Repeat("a", 63-len(scalebounds.ScaledObjectName("")))
	served(t, ns, fits, 1)
	long := fits + "b"
	if err := admin.Create(ctx, deployment(ns, long, 1)); err != nil {
		t.Fatal(err)
	}
	err := admin.Create(ctx, scaledObject(ns, long))
	refusedByChain(t, "a ScaledObject of 64 characters", err)
	if !strings.Contains(err.Error(), "deployment "+long+" needs a shorter name") {
		t.Fatalf("the refusal does not say what to shorten: %v", err)
	}
}

// The garbage collector releases an HPA that has another live owner when its ScaledObject is
// deleted: it takes the ScaledObject's reference away. That update is admitted, and so is
// KEDA's update of an HPA whose owners it does not change; adding a reference is judged as a
// create.
func TestHPAOwnersCanBeTakenAway(t *testing.T) {
	ns := environment(t, "owners")
	ctx := context.Background()
	dep, so := served(t, ns, "web", 2)
	h := hpa(ns, scalebounds.HPAName("web"), "web", so)
	h.OwnerReferences = append(h.OwnerReferences, metav1.OwnerReference{
		APIVersion: "apps/v1", Kind: "Deployment", Name: dep.Name, UID: dep.UID,
	})
	admitted(t, "the derived HPA with a second owner", admin.Create(ctx, h))
	h.Spec.MaxReplicas = 2
	admitted(t, "an update of the HPA that keeps its owners", admin.Update(ctx, h))
	h.OwnerReferences = h.OwnerReferences[1:]
	admitted(t, "the garbage collector taking the ScaledObject's reference away", admin.Update(ctx, h))
	// The owner left now blocks its deletion: a change of that reference, not a removal.
	blocking := h.DeepCopy()
	yes := true
	blocking.OwnerReferences[0].BlockOwnerDeletion = &yes
	refusedByChain(t, "an update that makes the owner left blockOwnerDeletion", admin.Update(ctx, blocking))
	// The garbage collector breaks a cycle of blocking owners by turning blockOwnerDeletion off:
	// a reference that blocks less is admitted.
	unblocking := blocking.DeepCopy()
	if err := admin.Get(ctx, client.ObjectKeyFromObject(h), unblocking); err != nil {
		t.Fatal(err)
	}
	unblocking.OwnerReferences[0].BlockOwnerDeletion = &yes
	unblocking.OwnerReferences = append(unblocking.OwnerReferences, metav1.OwnerReference{
		APIVersion: "keda.sh/v1alpha1", Kind: "ScaledObject", Name: so.GetName(), UID: so.GetUID(), Controller: &yes,
	})
	admitted(t, "the canonical controller added back with a blocking owner", admin.Update(ctx, unblocking))
	unblocking.OwnerReferences = unblocking.OwnerReferences[:1]
	admitted(t, "the controller taken away again", admin.Update(ctx, unblocking))
	no := false
	unblocking.OwnerReferences[0].BlockOwnerDeletion = &no
	admitted(t, "the garbage collector turning blockOwnerDeletion off", admin.Update(ctx, unblocking))
	if err := admin.Get(ctx, client.ObjectKeyFromObject(h), h); err != nil {
		t.Fatal(err)
	}
	h.OwnerReferences = append(h.OwnerReferences, metav1.OwnerReference{
		APIVersion: "keda.sh/v1alpha1", Kind: "ScaledObject", Name: "web-extra", UID: "made-up", Controller: &yes,
	})
	h.OwnerReferences[0].Controller = nil
	refusedByChain(t, "an owner added that is not the canonical ScaledObject", admin.Update(ctx, h))
}

// The strategy of an HPA's status keeps the stored spec but takes the request's metadata: a
// status write that hands the HPA to the ScaledObject of another workload is refused. The HPA
// controller's own status writes, which change no owner, do not reach the webhook, so its
// availability does not hold them up.
func TestHPAStatusCannotChangeController(t *testing.T) {
	ns := environment(t, "hpastatus")
	ctx := context.Background()
	_, so := served(t, ns, "web", 2)
	_, api := served(t, ns, "api", 2)
	h := hpa(ns, scalebounds.HPAName("web"), "web", so)
	admitted(t, "the HPA KEDA derives from the canonical ScaledObject", admin.Create(ctx, h))

	moved := h.DeepCopy()
	moved.OwnerReferences[0].Name, moved.OwnerReferences[0].UID = api.GetName(), api.GetUID()
	refusedByChain(t, "the HPA's controller changed through its status", admin.Status().Update(ctx, moved))

	h.Status.CurrentReplicas, h.Status.DesiredReplicas = 2, 2
	h.Status.Conditions = []autoscalingv2.HorizontalPodAutoscalerCondition{{
		Type: autoscalingv2.AbleToScale, Status: "True", Reason: "ReadyForNewScale", LastTransitionTime: metav1.Now(),
	}}
	if err := admin.Status().Update(ctx, h); err != nil {
		t.Fatal(err)
	}
	if got := answers.sentTo(ns, "horizontalpodautoscalers", "status"); got != 1 {
		t.Fatalf("a status write of the HPA controller reached the webhook: %d status requests, want only the refused one", got)
	}
}

// CreateRoot refuses a workload whose ScaledObject name KEDA cannot reconcile before it
// creates the Deployment: a Deployment left without an admissible ScaledObject would keep its
// replicas for good.
func TestCreateRootRefusesANameKEDACannotReconcile(t *testing.T) {
	ns := environment(t, "rootname")
	ctx := context.Background()
	long := strings.Repeat("a", 64-len(scalebounds.ScaledObjectName("")))
	err := chain(t, ns).CreateRoot(ctx, deployment(ns, long, 1), scaledObject(ns, long), false)
	if err == nil || !strings.Contains(err.Error(), "needs a shorter name") {
		t.Fatalf("CreateRoot of a name KEDA cannot reconcile: %v", err)
	}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: long}, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the deployment was stored: %v", err)
	}
}
