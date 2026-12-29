// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/webhook"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/predicates/rules"
	"k8s.io/apiserver/pkg/authentication/user"
	celenvironment "k8s.io/apiserver/pkg/cel/environment"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// finalizerWrite is an UPDATE as the API server hands it to admission.
type finalizerWrite struct {
	name        string
	resource    schema.GroupVersionResource
	kind        schema.GroupVersionKind
	subResource string
	old, obj    runtime.Object
}

var (
	deploymentsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	deploymentGVK  = schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	podsGVR        = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	podGVK         = schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	configMapsGVR  = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	configMapGVK   = schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
	hpasGVR        = schema.GroupVersionResource{Group: "autoscaling", Version: "v2", Resource: "horizontalpodautoscalers"}
	hpaGVK         = schema.GroupVersionKind{Group: "autoscaling", Version: "v2", Kind: "HorizontalPodAutoscaler"}
)

// finalizersHook is the finalizers registration, as the API server compiles it.
func finalizersHook(t *testing.T, exempt []string) (admissionregistrationv1.ValidatingWebhook, webhook.WebhookAccessor) {
	t.Helper()
	url := "https://cleanup.invalid/cleanup"
	hooks := barrier.CleanupWebhooks(admissionregistrationv1.WebhookClientConfig{URL: &url}, "loop-runtime-operator", exempt)
	i := slices.IndexFunc(hooks, func(h admissionregistrationv1.ValidatingWebhook) bool {
		return h.Name == "finalizers."+barrier.CleanupWebhookName
	})
	if i < 0 {
		t.Fatalf("no registration finalizers.%s", barrier.CleanupWebhookName)
	}
	return hooks[i], webhook.NewValidatingWebhookAccessor("finalizers", "cleanup", &hooks[i])
}

// sentToFinalizers tells whether the API server sends an UPDATE in namespace to the finalizers
// registration: one of its rules matches (predicates/rules) and its match conditions hold,
// evaluated by the API server's own compiler, with its budget and its conversion of the
// request (an empty subResource is left out). An error is an evaluation that failed: with the
// registration failing closed, the API server refuses the write without sending it.
func sentToFinalizers(t *testing.T, hook admissionregistrationv1.ValidatingWebhook, accessor webhook.WebhookAccessor, namespace string, w finalizerWrite) (bool, error) {
	t.Helper()
	attr := admission.NewAttributesRecord(w.obj, w.old, w.kind, namespace, "left", w.resource, w.subResource,
		admission.Update, &metav1.UpdateOptions{}, false, &user.DefaultInfo{Name: "system:serviceaccount:kube-system:replicaset-controller"})
	matched := false
	for _, r := range hook.Rules {
		m := rules.Matcher{Rule: r, Attr: attr}
		matched = matched || m.Matches()
	}
	if !matched {
		return false, nil
	}
	compiler := cel.NewConditionCompiler(celenvironment.MustBaseEnvSet(celenvironment.DefaultCompatibilityVersion()))
	versioned := &admission.VersionedAttributes{Attributes: attr, VersionedKind: w.kind, VersionedObject: w.obj, VersionedOldObject: w.old}
	res := accessor.GetCompiledMatcher(compiler).Match(context.Background(), versioned, nil, nil)
	return res.Matches, res.Error
}

func deploymentWith(finalizers ...string) *appsv1.Deployment {
	return &appsv1.Deployment{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop-production", Name: "left", Finalizers: finalizers}}
}

func manyFinalizers(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("example.com/f%06d", i)
	}
	return out
}

// The finalizers registration is chosen by what the UPDATE does, not by where (#1323): the API
// server sends it every UPDATE that holds some finalizer more times than before, of any
// resource of any group, through the object or any subresource, outside the exempt namespaces.
// Up to finalizersExactBound finalizers it sends no other; past it, it may send some that add
// none, which the handler admits. However long the lists, its conditions stay within the API
// server's CEL budget: an evaluation past it would refuse the write, a removal among them.
func TestFinalizerConditionsDecideOnWhatTheUpdateDoes(t *testing.T) {
	exempt := barrier.ExemptNamespaces("loop-runtime-system", "cell-infra")
	hook, accessor := finalizersHook(t, exempt)
	deployment := func(name, sub string, old, obj []string) finalizerWrite {
		return finalizerWrite{name, deploymentsGVR, deploymentGVK, sub, deploymentWith(old...), deploymentWith(obj...)}
	}
	pod := func(f ...string) *corev1.Pod {
		return &corev1.Pod{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}, ObjectMeta: metav1.ObjectMeta{Name: "left", Finalizers: f}}
	}
	configMap := func(f ...string) *corev1.ConfigMap {
		return &corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}, ObjectMeta: metav1.ObjectMeta{Name: "left", Finalizers: f}}
	}
	hpa := func(f ...string) *autoscalingv2.HorizontalPodAutoscaler {
		return &autoscalingv2.HorizontalPodAutoscaler{TypeMeta: metav1.TypeMeta{APIVersion: "autoscaling/v2", Kind: "HorizontalPodAutoscaler"}, ObjectMeta: metav1.ObjectMeta{Name: "left", Finalizers: f}}
	}
	scaled := func(n int32) *autoscalingv1.Scale {
		return &autoscalingv1.Scale{TypeMeta: metav1.TypeMeta{APIVersion: "autoscaling/v1", Kind: "Scale"},
			ObjectMeta: metav1.ObjectMeta{Name: "left"}, Spec: autoscalingv1.ScaleSpec{Replicas: n}}
	}
	for _, c := range []struct {
		w    finalizerWrite
		want bool
	}{
		{deployment("a new finalizer on the object", "", []string{"a"}, []string{"a", "b"}), true},
		{deployment("a new finalizer through the status", "status", []string{"a"}, []string{"a", "b"}), true},
		{deployment("the first finalizer on the object", "", nil, []string{"a"}), true},
		{deployment("the first finalizer through the status", "status", nil, []string{"a"}), true},
		{deployment("a finalizer swapped for another", "", []string{"a"}, []string{"b"}), true},
		{deployment("two finalizers swapped for one other", "status", []string{"a", "b"}, []string{"c"}), true},
		{deployment("a finalizer held once more, the list shorter", "status", []string{"a", "b", "c"}, []string{"a", "a"}), true},
		{deployment("a finalizer held once more, the list as long", "status", []string{"a", "b"}, []string{"a", "a"}), true},
		{deployment("a finalizer held once more", "", []string{"a"}, []string{"a", "a"}), true},
		{finalizerWrite{"a Pod's first finalizer through the status", podsGVR, podGVK, "status", pod(), pod("a")}, true},
		{finalizerWrite{"a ConfigMap's new finalizer", configMapsGVR, configMapGVK, "", configMap("a"), configMap("a", "b")}, true},
		{finalizerWrite{"an autoscaling/v2 object's new finalizer through the status", hpasGVR, hpaGVK, "status", hpa(), hpa("a")}, true},
		{deployment("a finalizer removed", "", []string{"a", "b"}, []string{"a"}), false},
		{deployment("the finalizers reordered", "", []string{"a", "b"}, []string{"b", "a"}), false},
		{deployment("nothing about finalizers", "status", []string{"a"}, []string{"a"}), false},
		{finalizerWrite{"a Scale, which has none", deploymentsGVR, schema.GroupVersionKind{Group: "autoscaling", Version: "v1", Kind: "Scale"}, "scale", scaled(1), scaled(2)}, false},
	} {
		got, err := sentToFinalizers(t, hook, accessor, "shop-production", c.w)
		if err != nil {
			t.Errorf("%s: the API server would refuse it: %v", c.w.name, err)
		} else if got != c.want {
			t.Errorf("%s: sent %t, want %t", c.w.name, got, c.want)
		}
	}
	// Past the bound, an UPDATE is sent whenever its finalizers change, the handler counts,
	// and neither list is counted in CEL whatever the length of the other.
	for _, n := range []int{1500, 60000} {
		long := manyFinalizers(n)
		for _, c := range []struct {
			w    finalizerWrite
			want bool
		}{
			{deployment(fmt.Sprintf("a status write of %d finalizers that changes none", n), "status", long, long), false},
			{deployment(fmt.Sprintf("the last of %d finalizers removed", n), "", long, long[:n-1]), true},
			{deployment(fmt.Sprintf("one of %d finalizers swapped for another", n), "status", long, append(slices.Clone(long[:n-1]), "example.com/new")), true},
			{deployment(fmt.Sprintf("a finalizer added to %d", n), "status", long, append(slices.Clone(long), "example.com/new")), true},
			{deployment(fmt.Sprintf("%d finalizers down to 32", n), "", long, long[:32]), true},
			{deployment(fmt.Sprintf("32 finalizers up to %d", n), "status", long[:32], long), true},
			{deployment(fmt.Sprintf("%d finalizers down to %d with a new one", n, n-2), "status", long, append(slices.Clone(long[:n-3]), "example.com/new")), true},
		} {
			got, err := sentToFinalizers(t, hook, accessor, "shop-production", c.w)
			if err != nil {
				t.Errorf("%s: the API server would refuse it: %v", c.w.name, err)
			} else if got != c.want {
				t.Errorf("%s: sent %t, want %t", c.w.name, got, c.want)
			}
		}
		// A length that fails decides the test. The next one is longer, and a condition that
		// counts finalizers costs the square of the length: at 60000 the evaluation takes
		// longer than the go test timeout, and a test that times out reports none of the
		// failures it already found.
		if t.Failed() {
			t.FailNow()
		}
	}
	// Across the bound: 33 finalizers, 31 kept and a new one.
	across := manyFinalizers(33)
	if got, err := sentToFinalizers(t, hook, accessor, "shop-production",
		deployment("33 finalizers down to 32 with a new one", "status", across, append(slices.Clone(across[:31]), "example.com/new"))); err != nil || !got {
		t.Errorf("33 finalizers down to 32 with a new one: sent %t, %v", got, err)
	}
	for _, ns := range exempt {
		if got, err := sentToFinalizers(t, hook, accessor, ns, deployment("exempt", "", nil, []string{"a"})); got || err != nil {
			t.Errorf("an UPDATE that adds a finalizer in the exempt namespace %s: sent %t, %v", ns, got, err)
		}
	}
}
