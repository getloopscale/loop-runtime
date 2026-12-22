// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/getloopscale/loop-runtime/operators/api/objectcontract"
)

// autoscalerObject is an HPA or a ScaledObject of this owner in env, targeting the
// Deployment named target.
func autoscalerObject(gvk schema.GroupVersionKind, name, uid, target string) *unstructured.Unstructured {
	u := child{gvk: gvk, name: name, uid: uid, labelled: true, revision: "1"}.object()
	u.Object["spec"] = map[string]any{"scaleTargetRef": map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": target}}
	return u
}

// handoffFixture is the Deployment web of this owner with an HPA scaling it, both recorded,
// and a client that counts the writes besides the journal's.
func handoffFixture(t *testing.T, extra ...*unstructured.Unstructured) (*ScaleHandoff, *int) {
	t.Helper()
	writes := 0
	count := func(obj client.Object) {
		if obj.GetObjectKind().GroupVersionKind().Kind != "ConfigMap" {
			writes++
		}
	}
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			count(obj)
			return c.Patch(ctx, obj, patch, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			count(obj)
			return c.Delete(ctx, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			count(obj)
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	deploy := child{gvk: gvkDeploymentTest, name: "web", uid: "u-web", labelled: true, revision: "1"}.object()
	deploy.Object["spec"] = map[string]any{"replicas": int64(3)}
	objs := append([]*unstructured.Unstructured{deploy, autoscalerObject(gvkHPA, "web", "u-hpa", "web")}, extra...)
	records := []*Record{record(gvkDeploymentTest, "deployments", "web", "u-web", 1), record(gvkHPA, "horizontalpodautoscalers", "web", "u-hpa", 1)}
	for _, o := range objs {
		if err := c.Create(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	a, _ := pruneFixtureWith(t, c, nil, records)
	return &ScaleHandoff{Applier: a}, &writes
}

func scaledWorkload() Desired {
	d := desiredObject(gvkDeploymentTest, map[string]any{"template": map[string]any{}}, objectcontract.ScalingAutoscaled)
	return d
}

// Codex on #1074, third review: the handoff retired the writers its caller named without
// checking what they were. Every writer to retire and the autoscaler to apply are checked
// before any write: an HPA or a ScaledObject, in the workload's namespace, targeting it, not
// derived from another object, and (for a writer to retire) the UID recorded for this owner.
func TestEveryWriterOfAHandoffIsCheckedBeforeAnyWrite(t *testing.T) {
	ctx := context.Background()
	hpaRef := ObjectRef{GVK: gvkHPA, Namespace: "env", Name: "web", UID: "u-hpa"}
	keda := desiredObject(gvkScaledObject, map[string]any{"scaleTargetRef": map[string]any{"name": "web"}})
	yes := true
	derived := autoscalerObject(gvkHPA, "keda-hpa-web", "u-derived", "web")
	derived.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "keda.sh/v1alpha1", Kind: "ScaledObject", Name: "x", UID: "u-x", Controller: &yes}})
	cases := []struct {
		name  string
		extra []*unstructured.Unstructured
		from  ObjectRef
		to    Desired
	}{
		{"a writer without its UID", nil, ObjectRef{GVK: gvkHPA, Namespace: "env", Name: "web"}, keda},
		{"a writer that is no autoscaler", nil, ObjectRef{GVK: gvkMiddlewareTest, Namespace: "env", Name: "web", UID: "u-hpa"}, keda},
		{"a writer of another namespace", nil, ObjectRef{GVK: gvkHPA, Namespace: "other", Name: "web", UID: "u-hpa"}, keda},
		{"a writer whose UID is not recorded", []*unstructured.Unstructured{autoscalerObject(gvkHPA, "spare", "u-spare", "web")},
			ObjectRef{GVK: gvkHPA, Namespace: "env", Name: "spare", UID: "u-spare"}, keda},
		{"a writer targeting another workload", nil, hpaRef, keda},
		{"a derived writer", []*unstructured.Unstructured{derived}, ObjectRef{GVK: gvkHPA, Namespace: "env", Name: "keda-hpa-web", UID: "u-derived"}, keda},
		{"a destination targeting another workload", nil, hpaRef,
			desiredObject(gvkScaledObject, map[string]any{"scaleTargetRef": map[string]any{"name": "api"}})},
		{"a destination that is no autoscaler", nil, hpaRef, desiredObject(gvkMiddlewareTest, map[string]any{})},
	}
	for _, c := range cases {
		h, writes := handoffFixture(t, c.extra...)
		if c.name == "a writer targeting another workload" {
			hpa := autoscalerObject(gvkHPA, "web", "u-hpa", "api")
			live := &unstructured.Unstructured{}
			live.SetGroupVersionKind(gvkHPA)
			if err := h.Applier.Reader.Get(ctx, client.ObjectKey{Namespace: "env", Name: "web"}, live); err != nil {
				t.Fatal(err)
			}
			live.Object["spec"] = hpa.Object["spec"]
			if err := h.Applier.Writer.Update(ctx, live); err != nil {
				t.Fatal(err)
			}
		}
		if c.name == "a writer whose UID is not recorded" || c.name == "a derived writer" {
			// Recorded under another UID, or not at all: either way not this writer's.
			_ = c
		}
		err := h.SwitchAutoscaler(ctx, scaledWorkload(), []ObjectRef{c.from}, c.to)
		if !errors.Is(err, ErrWriterUnverified) || *writes != 0 {
			t.Errorf("%s: err = %v after %d writes, want ErrWriterUnverified before any write", c.name, err, *writes)
		}
	}

	h, writes := handoffFixture(t)
	if err := h.retire(ctx, ObjectRef{GVK: gvkHPA, Namespace: "env", Name: "web"}); !errors.Is(err, ErrWriterUnverified) || *writes != 0 {
		t.Errorf("retire without a UID: err = %v after %d writes, want ErrWriterUnverified", err, *writes)
	}
}

// Codex on #1074, third review: an autoscaler CREATE whose outcome is unknown may have stored
// a writer of the workload. No handoff starts while one the create-uid webhook admitted is in
// flight in the namespace, unless it is the autoscaler the handoff applies. One it never
// admitted is aborted, so it cannot store anything later, and the handoff goes on.
func TestAHandoffWaitsForAnAutoscalerCreateInFlight(t *testing.T) {
	ctx := context.Background()
	h, writes := handoffFixture(t)
	op := Operation{ID: "op-pending-hpa", Kind: OpCreate, Ref: ObjectRef{GVK: gvkHPA, Namespace: "env", Name: "other"},
		Resource: "horizontalpodautoscalers", Generation: 1, Revision: 10}
	if err := h.Applier.Journal.Begin(ctx, op); err != nil {
		t.Fatal(err)
	}
	admitted := Admission{Operation: op.ID, Group: "autoscaling", Resource: "horizontalpodautoscalers", Namespace: "env", Name: "other", UID: "u-other"}
	if err := h.Applier.Journal.Admit(ctx, admitted); err != nil {
		t.Fatal(err)
	}
	hpaRef := ObjectRef{GVK: gvkHPA, Namespace: "env", Name: "web", UID: "u-hpa"}
	keda := desiredObject(gvkScaledObject, map[string]any{"scaleTargetRef": map[string]any{"name": "web"}})
	err := h.SwitchAutoscaler(ctx, scaledWorkload(), []ObjectRef{hpaRef}, keda)
	if !errors.Is(err, ErrWriterPending) || *writes != 0 {
		t.Errorf("switch: err = %v after %d writes, want ErrWriterPending before any write", err, *writes)
	}
	manual := desiredObject(gvkDeploymentTest, map[string]any{"replicas": int64(3)}, objectcontract.ScalingManual)
	if err := h.ToManual(ctx, manual, []ObjectRef{hpaRef}); !errors.Is(err, ErrWriterPending) || *writes != 0 {
		t.Errorf("to manual: err = %v after %d writes, want ErrWriterPending before any write", err, *writes)
	}

	unsent := op
	unsent.ID, unsent.Ref.Name = "op-unsent-hpa", "unsent"
	if err := h.Applier.Journal.Complete(ctx, op.ID, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.Applier.Journal.Begin(ctx, unsent); err != nil {
		t.Fatal(err)
	}
	if err := h.SwitchAutoscaler(ctx, scaledWorkload(), []ObjectRef{hpaRef}, keda); errors.Is(err, ErrWriterPending) {
		t.Errorf("switch with an unadmitted CREATE: err = %v, want it aborted and the handoff going on", err)
	}
	if pending, err := h.Applier.Journal.Pending(ctx); err != nil || len(pending) != 0 {
		t.Errorf("pending %+v err %v, want the unadmitted CREATE aborted", pending, err)
	}
}

// Codex on #1074, third review: requireHeld took any owner but the declarative manager for
// the one the handoff authorized. Only the handoff manager's apply, or the HPA controller's
// write through /scale, holds the count.
func TestOnlyTheHandoffOrTheScaleControllerHoldsTheCount(t *testing.T) {
	entry := func(manager string, op metav1.ManagedFieldsOperationType, sub string) metav1.ManagedFieldsEntry {
		return metav1.ManagedFieldsEntry{Manager: manager, Operation: op, Subresource: sub, APIVersion: "apps/v1", FieldsType: "FieldsV1",
			FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:replicas":{}}}`)}}
	}
	cases := []struct {
		name    string
		entries []metav1.ManagedFieldsEntry
		ok      bool
	}{
		{"the handoff manager", []metav1.ManagedFieldsEntry{entry(ManagerScaleHandoff, metav1.ManagedFieldsOperationApply, "")}, true},
		{"the HPA controller through /scale", []metav1.ManagedFieldsEntry{entry("kube-controller-manager", metav1.ManagedFieldsOperationUpdate, "scale")}, true},
		{"nobody", nil, false},
		{"the declarative configuration", []metav1.ManagedFieldsEntry{entry(ManagerDeclarative, metav1.ManagedFieldsOperationApply, "")}, false},
		{"someone's update", []metav1.ManagedFieldsEntry{entry("someone", metav1.ManagedFieldsOperationUpdate, "")}, false},
		{"kubectl through /scale", []metav1.ManagedFieldsEntry{entry("kubectl", metav1.ManagedFieldsOperationUpdate, "scale")}, false},
		{"the handoff and a stranger", []metav1.ManagedFieldsEntry{entry(ManagerScaleHandoff, metav1.ManagedFieldsOperationApply, ""),
			entry("someone", metav1.ManagedFieldsOperationApply, "")}, false},
	}
	for _, c := range cases {
		u := child{gvk: gvkDeploymentTest, name: "web", uid: "u-web", labelled: true}.object()
		u.SetManagedFields(c.entries)
		if err := requireHeld(u); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}
