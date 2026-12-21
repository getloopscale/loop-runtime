// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// Found in kind on #1074: a write refused by its precondition, whose end the journal then
// failed to record, was taken for a plain precondition failure and the handoff step started
// again, on a journal it could no longer trust. A failure to record the end of a write stops
// the step.
func TestJournalFailureAfterARefusedWriteStopsTheStep(t *testing.T) {
	ctx := context.Background()
	sent := 0
	refused := false
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			o := &client.ApplyOptions{}
			o.ApplyOptions(opts)
			if len(o.DryRun) > 0 {
				return nil
			}
			sent++
			refused = true
			return apierrors.NewConflict(schema.GroupResource{Group: "traefik.io", Resource: "middlewares"}, "settings", errors.New("the object has been modified"))
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*corev1.ConfigMap); ok && refused {
				return errors.New("journal unavailable")
			}
			return c.Update(ctx, obj, opts...)
		},
	}).Build()
	mw := child{gvk: gvkMiddlewareTest, name: "settings", uid: "u-mw", labelled: true, revision: "1", op: "op-mw"}.object()
	mw.Object["spec"] = map[string]any{"headers": map[string]any{"customRequestHeaders": map[string]any{"X-Release": "a"}}}
	if err := c.Create(ctx, mw); err != nil {
		t.Fatal(err)
	}
	j := newJournal(t, c)
	if err := j.Complete(ctx, "op-mw", record(gvkMiddlewareTest, "middlewares", "settings", "u-mw", 1)); err != nil {
		t.Fatal(err)
	}
	authorize(t, j, 2)
	a := &Applier{Writer: c, Reader: c, Journal: j, Owner: Owner{UID: testOwner, Revision: 2}, Generation: 1}
	want := &unstructured.Unstructured{}
	want.SetGroupVersionKind(gvkMiddlewareTest)
	want.SetNamespace("env")
	want.SetName("settings")
	want.Object["spec"] = map[string]any{"headers": map[string]any{"customRequestHeaders": map[string]any{"X-Release": "b"}}}

	h := &ScaleHandoff{Applier: a}
	err := h.applyStep(ctx, Desired{Object: want})
	if err == nil {
		t.Fatal("the step succeeded with the journal unavailable")
	}
	var pre *PreconditionError
	if errors.As(err, &pre) {
		t.Errorf("the error still reads as a precondition failure, which restarts a step: %v", err)
	}
	if sent != 1 || h.Restarts != 0 {
		t.Errorf("the step sent %d writes and restarted %d times, want 1 and 0: %v", sent, h.Restarts, err)
	}
}
