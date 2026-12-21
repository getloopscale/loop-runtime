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
	created, err := j.Created(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if created["a"] != (ObjectRef{Name: "web"}).String() || created["b"] != "" {
		t.Errorf("created = %v, want only the CREATE a, with its object", created)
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

// After a CREATE, the create manager owns every field it sent. Left that way, the first
// declarative apply that changes one of them (a revision label, a field the API server
// defaulted inside an atomic list) conflicts with it, as the kind tests showed. The create
// manager keeps only the create-only paths and the operation annotation; its entry is never
// emptied, because cleared managed fields hand every field to "before-first-apply".
func TestCreateManagerKeepsOnlyTheCreateOnlyPaths(t *testing.T) {
	annotation := `"f:annotations":{"f:` + AnnotationOperation + `":{}}`
	fields := `{"f:metadata":{` + annotation + `,"f:labels":{"f:app":{}}},"f:spec":{"f:ports":{"k:{\"port\":80,\"protocol\":\"TCP\"}":{".":{},"f:port":{}}},"f:selector":{}}}`
	entry := func(manager, raw string) metav1.ManagedFieldsEntry {
		return metav1.ManagedFieldsEntry{Manager: manager, Operation: metav1.ManagedFieldsOperationUpdate,
			APIVersion: "v1", FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(raw)}}
	}
	other := `{"f:metadata":{"f:annotations":{"f:other":{}}}}`
	entries := []metav1.ManagedFieldsEntry{entry(ManagerCreate, fields), entry("argo-rollouts", other)}

	got, changed, err := releaseCreateOwnership(entries, [][]string{{"spec", "selector"}})
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v, want a change", changed, err)
	}
	if len(got) != 2 || got[0].Manager != ManagerCreate || got[1].Manager != "argo-rollouts" {
		t.Fatalf("entries %+v, want the create manager and argo-rollouts", got)
	}
	if want := `{"f:metadata":{` + annotation + `},"f:spec":{"f:selector":{}}}`; string(got[0].FieldsV1.Raw) != want {
		t.Errorf("the create manager owns %s, want %s", got[0].FieldsV1.Raw, want)
	}
	if string(got[1].FieldsV1.Raw) != other {
		t.Errorf("another manager's fields changed to %s", got[1].FieldsV1.Raw)
	}

	again, changed, err := releaseCreateOwnership(got, [][]string{{"spec", "selector"}})
	if err != nil || changed || len(again) != 2 {
		t.Errorf("a second release changed=%v err=%v entries=%d, want no change", changed, err, len(again))
	}

	only, changed, err := releaseCreateOwnership(entries[:1], nil)
	if err != nil || !changed || len(only) != 1 {
		t.Fatalf("changed=%v err=%v entries=%d, want one changed entry", changed, err, len(only))
	}
	if want := `{"f:metadata":{` + annotation + `}}`; string(only[0].FieldsV1.Raw) != want {
		t.Errorf("with no create-only paths the create manager owns %s, want %s", only[0].FieldsV1.Raw, want)
	}

	if _, _, err := releaseCreateOwnership([]metav1.ManagedFieldsEntry{entry(ManagerCreate, `{"f:data":{}}`)}, nil); err == nil {
		t.Error("an entry left with nothing to own was emptied, want an error")
	}
}

// KEDA copies the labels and annotations of a ScaledObject to the HPA it makes, the owner
// label and the operation annotation included. Neither alone makes an object ours: Prune
// deleted that HPA on every reconcile in the kind tests. An object is ours when it carries
// the owner label and the create manager's entry, or the annotation of a CREATE the journal
// recorded for that very object.
func TestOnlyWhatTheOperatorCreatedIsOwned(t *testing.T) {
	a := &Applier{Owner: Owner{UID: "owner-1", Revision: 1}}
	object := func(kind, name string, labelled bool, manager, operation string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("v1")
		u.SetKind(kind)
		u.SetNamespace("ns")
		u.SetName(name)
		if labelled {
			u.SetLabels(map[string]string{LabelOwnerUID: "owner-1"})
		}
		if operation != "" {
			u.SetAnnotations(map[string]string{AnnotationOperation: operation})
		}
		if manager != "" {
			u.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: manager, Operation: metav1.ManagedFieldsOperationUpdate}})
		}
		return u
	}
	scaledObject := object("ScaledObject", "web", false, "", "")
	created := map[string]string{"op-1": RefOf(scaledObject).String()}
	cases := []struct {
		name string
		obj  *unstructured.Unstructured
		want bool
	}{
		{"created by the operator", object("ScaledObject", "web", true, ManagerCreate, "op-0"), true},
		{"label and annotation copied by another controller", object("HorizontalPodAutoscaler", "keda-hpa-web", true, "keda", "op-1"), false},
		{"label lost, CREATE in the journal", object("ScaledObject", "web", false, ManagerCreate, "op-1"), true},
		{"no label, unknown operation", object("ScaledObject", "web", false, ManagerCreate, "op-9"), false},
	}
	for _, c := range cases {
		if got := a.owns(c.obj, created); got != c.want {
			t.Errorf("%s: owns = %v, want %v", c.name, got, c.want)
		}
	}
}
