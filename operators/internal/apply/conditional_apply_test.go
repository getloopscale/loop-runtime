// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"encoding/json"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// Codex on #1074: an apply is also a create. One delayed past the deletion of its object
// would store it again, and its end was read from the object being gone. Every apply of an
// existing object, the dry run included, names the UID and the resourceVersion it read.
func TestEveryApplyNamesTheUIDAndVersionItRead(t *testing.T) {
	ctx := context.Background()
	type sent struct {
		uid, rv string
		dry     bool
	}
	var applies []sent
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Apply: func(_ context.Context, _ client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			raw, err := json.Marshal(obj)
			if err != nil {
				return err
			}
			u := &unstructured.Unstructured{}
			if err := json.Unmarshal(raw, &u.Object); err != nil {
				return err
			}
			o := &client.ApplyOptions{}
			o.ApplyOptions(opts)
			applies = append(applies, sent{uid: string(u.GetUID()), rv: u.GetResourceVersion(), dry: len(o.DryRun) > 0})
			return nil
		},
	}).Build()
	mw := child{gvk: gvkMiddlewareTest, name: "settings", uid: "u-mw", labelled: true, revision: "1", op: "op-mw"}.object()
	mw.Object["spec"] = map[string]any{"headers": map[string]any{"customRequestHeaders": map[string]any{"X-Release": "a"}}}
	if err := c.Create(ctx, mw); err != nil {
		t.Fatal(err)
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(gvkMiddlewareTest)
	if err := c.Get(ctx, client.ObjectKeyFromObject(mw), live); err != nil {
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
	if _, err := a.Apply(ctx, Desired{Object: want}); err != nil {
		t.Fatal(err)
	}
	if len(applies) < 2 {
		t.Fatalf("applies sent: %+v, want the dry run and the write", applies)
	}
	for _, s := range applies {
		if s.uid != "u-mw" || s.rv != live.GetResourceVersion() {
			t.Errorf("apply (dry run %v) sent UID %q and resourceVersion %q, want %q and %q", s.dry, s.uid, s.rv, "u-mw", live.GetResourceVersion())
		}
	}

	// Without the UID, the write is refused before it is journaled.
	cfg := declarative(want, nil)
	cfg.SetResourceVersion(live.GetResourceVersion())
	ref := RefOf(live)
	if err := a.applyAs(ctx, cfg, ref, ManagerDeclarative, false, nil); err == nil {
		t.Error("an apply without the UID read was sent")
	}
	ref.UID = ""
	if err := a.applyAs(ctx, cfg, ref, ManagerDeclarative, false, nil); err == nil {
		t.Error("an apply from a read without a UID was sent")
	}
	if pending, _ := j.Pending(ctx); len(pending) != 0 {
		t.Errorf("a refused apply left %v in the journal", pending)
	}
}

// Without the UID, an apply's end cannot be read from the object being gone: it could still
// create the object again.
func TestApplyWithoutUIDDoesNotEndWhenTheObjectIsGone(t *testing.T) {
	op := applyOp()
	op.Ref.UID = ""
	if j, err := judge(op, nil, nil, testIdentity); err != nil || j.ended {
		t.Errorf("an apply without a UID precondition ended on the object being gone: %+v, %v", j, err)
	}
}
