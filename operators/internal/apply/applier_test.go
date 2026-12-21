// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func service() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata": map[string]any{
			"name": "web-stable", "namespace": "env",
			"resourceVersion": "7", "uid": "u-1", "generation": int64(2),
			"managedFields": []any{map[string]any{"manager": "x"}},
		},
		"spec": map[string]any{
			"selector": map[string]any{"app": "web"},
			"ports":    []any{map[string]any{"port": int64(8080)}},
		},
		"status": map[string]any{"loadBalancer": map[string]any{}},
	}}
}

func TestDeclarativeConfigurationNeverDeclaresCreateOnlyFields(t *testing.T) {
	cfg := declarative(service(), [][]string{{"spec", "selector"}})
	if _, found, _ := unstructured.NestedFieldNoCopy(cfg.Object, "spec", "selector"); found {
		t.Error("the apply configuration declares spec.selector, which Argo Rollouts owns after bootstrap")
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(cfg.Object, "spec", "ports"); !found {
		t.Error("the apply configuration lost spec.ports")
	}
	for _, f := range []string{"resourceVersion", "uid", "generation", "managedFields"} {
		if _, found, _ := unstructured.NestedFieldNoCopy(cfg.Object, "metadata", f); found {
			t.Errorf("the apply configuration carries metadata.%s, which the server owns", f)
		}
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(cfg.Object, "status"); found {
		t.Error("the apply configuration carries status")
	}
}

func TestSameContentIgnoresOnlyWhatEveryWriteChanges(t *testing.T) {
	a, b := service(), service()
	b.SetResourceVersion("8")
	b.SetGeneration(3)
	b.SetManagedFields(nil)
	if !sameContent(a, b) {
		t.Error("objects that differ only in resourceVersion, generation and managedFields compare different")
	}
	if err := unstructured.SetNestedField(b.Object, int64(9090), "spec", "ports"); err != nil {
		t.Fatal(err)
	}
	if sameContent(a, b) {
		t.Error("objects with different ports compare equal")
	}
}

func TestHoldsApplyReadsOnlyApplyEntries(t *testing.T) {
	obj := service()
	obj.SetManagedFields([]metav1.ManagedFieldsEntry{
		{Manager: ManagerDeclarative, Operation: metav1.ManagedFieldsOperationUpdate},
	})
	if HoldsApply(obj, ManagerDeclarative) {
		t.Error("an Update entry counted as an Apply entry")
	}
	obj.SetManagedFields(append(obj.GetManagedFields(),
		metav1.ManagedFieldsEntry{Manager: ManagerDeclarative, Operation: metav1.ManagedFieldsOperationApply}))
	if !HoldsApply(obj, ManagerDeclarative) {
		t.Error("the Apply entry was not found")
	}
}

func TestConflictsAreSplitIntoFieldAndPrecondition(t *testing.T) {
	a := &Applier{}
	ref := ObjectRef{Name: "web"}
	field := apierrors.NewApplyConflict([]metav1.StatusCause{{Type: metav1.CauseTypeFieldManagerConflict, Field: ".spec.selector"}}, "conflict")
	var conflict *ConflictError
	if err := a.writeError(ref, field); !asError(err, &conflict) {
		t.Errorf("a field manager conflict became %T", err)
	}
	stale := apierrors.NewConflict(schema.GroupResource{Resource: "services"}, "web", nil)
	var pre *PreconditionError
	if err := a.writeError(ref, stale); !asError(err, &pre) {
		t.Errorf("a resourceVersion conflict became %T", err)
	}
}

func TestRequestsCarryTheAuditIDOfTheirOperation(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Audit-ID")
	}))
	defer srv.Close()
	cfg := &rest.Config{Host: srv.URL}
	SendAuditIDs(cfg)
	rt, err := rest.TransportFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(WithAuditID(context.Background(), "op-1"), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got != "op-1" {
		t.Errorf("Audit-ID = %q, want op-1", got)
	}
}

func TestOperationIDsAreUUIDs(t *testing.T) {
	id := newOperationID()
	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[14] != '4' {
		t.Errorf("operation id %q is not a version 4 UUID", id)
	}
	if newOperationID() == id {
		t.Error("two operation ids are equal")
	}
}

func TestJournalKeepsAnOperationUntilItCompletes(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().Build()
	j := &ConfigMapJournal{Client: c, Reader: c, Namespace: "env", Name: "journal"}
	op := Operation{ID: "a", Kind: OpCreate, Ref: ObjectRef{Name: "web"}, Revision: 2}
	if err := j.Begin(ctx, op); err != nil {
		t.Fatal(err)
	}
	if err := j.Begin(ctx, Operation{ID: "b", Kind: OpDelete, Ref: ObjectRef{Name: "old"}}); err != nil {
		t.Fatal(err)
	}
	pending, err := j.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 || pending[0].ID != "a" || pending[0].Revision != 2 {
		t.Fatalf("pending = %+v", pending)
	}
	if err := j.Complete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	pending, err = j.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ID != "b" {
		t.Fatalf("after completing a, pending = %+v", pending)
	}
	created, err := j.CreatedNames(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !created["a"] || created["b"] {
		t.Errorf("created = %v, want only the CREATE a", created)
	}
}

func TestRevisionOfAnUnlabelledObjectIsNone(t *testing.T) {
	if got := revisionOf(service()); got != -1 {
		t.Errorf("revision = %d, want -1", got)
	}
	obj := service()
	obj.SetLabels(map[string]string{LabelRevision: "4"})
	if got := revisionOf(obj); got != 4 {
		t.Errorf("revision = %d, want 4", got)
	}
}

func TestDeleteRequiresTheIdentityThatWasRead(t *testing.T) {
	a := &Applier{}
	if err := a.Delete(context.Background(), ObjectRef{Name: "web"}); err == nil {
		t.Error("a delete without UID and resourceVersion was sent")
	}
}

func asError[T error](err error, target *T) bool {
	return errors.As(err, target)
}
