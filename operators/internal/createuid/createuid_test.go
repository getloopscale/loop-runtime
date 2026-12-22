// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package createuid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

const operator = "system:serviceaccount:loop-runtime-system:loop-runtime-operator"

// fakeFence admits the operations in open and records every request it is asked about.
type fakeFence struct {
	open  map[string]bool
	asked []Request
}

func (f *fakeFence) Admit(_ context.Context, req Request) error {
	f.asked = append(f.asked, req)
	if !f.open[req.Operation] {
		return errors.New("the operation is not open")
	}
	return nil
}

func review(t *testing.T, f *fakeFence, user string, op admissionv1.Operation, object string) *admissionv1.AdmissionResponse {
	t.Helper()
	return reviewOf(t, f, user, op, object, false)
}

func reviewOf(t *testing.T, f *fakeFence, user string, op admissionv1.Operation, object string, dryRun bool) *admissionv1.AdmissionResponse {
	t.Helper()
	in := admissionv1.AdmissionReview{Request: &admissionv1.AdmissionRequest{
		DryRun: &dryRun,
		UID:    types.UID("review-uid"), Operation: op, Object: runtime.RawExtension{Raw: []byte(object)},
		Resource:  metav1.GroupVersionResource{Group: "traefik.io", Version: "v1alpha1", Resource: "middlewares"},
		Namespace: "env", UserInfo: authenticationv1.UserInfo{Username: user},
	}}
	in.APIVersion, in.Kind = "admission.k8s.io/v1", "AdmissionReview"
	body, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	h, err := Handler(Config{Operator: operator, Fence: f})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	out := admissionv1.AdmissionReview{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Response
}

func withOperation(id string) string {
	return `{"metadata":{"name":"web","uid":"object-uid-1","annotations":{"` + OperationAnnotation + `":"` + id + `"}}}`
}

// A CREATE is answered with the UID of the object in the request, never the UID of the
// review. Other operations, and an object without a UID, get no annotation.
func TestTheWebhookNamesTheUIDOfTheCreatedObject(t *testing.T) {
	f := &fakeFence{open: map[string]bool{"op-1": true}}
	r := review(t, f, operator, admissionv1.Create, withOperation("op-1"))
	if !r.Allowed || r.UID != "review-uid" || r.AuditAnnotations[annotationKey] != "object-uid-1" {
		t.Errorf("create: %+v, want allowed, the review's UID and the object's UID annotated", r)
	}
	r = review(t, f, "someone", admissionv1.Create, `{"metadata":{"name":"web","uid":"object-uid-2"}}`)
	if !r.Allowed || r.AuditAnnotations[annotationKey] != "object-uid-2" {
		t.Errorf("create by another user: %+v, want allowed with the object's UID annotated", r)
	}
	for name, got := range map[string]*admissionv1.AdmissionResponse{
		"update":         review(t, f, operator, admissionv1.Update, `{"metadata":{"name":"web","uid":"object-uid-1"}}`),
		"create, no uid": review(t, f, "someone", admissionv1.Create, `{"metadata":{"name":"web"}}`),
		"create, broken": review(t, f, "someone", admissionv1.Create, `[1]`),
	} {
		if !got.Allowed || len(got.AuditAnnotations) != 0 {
			t.Errorf("%s: %+v, want allowed with no annotation", name, got)
		}
	}
	if AuditAnnotation != "create-uid.runtime.getloopscale.com/object-uid" {
		t.Errorf("audit annotation key %q", AuditAnnotation)
	}
}

// TestTheWebhookDeniesACreateWhoseOperationIsNotOpen: the operator's CREATE is admitted only
// through the fence, with the operation, the object and its UID; a refused fence, a missing
// operation and an unreadable object are denied. Another user's CREATE, even with a copied
// operation, is not fenced.
func TestTheWebhookDeniesACreateWhoseOperationIsNotOpen(t *testing.T) {
	f := &fakeFence{open: map[string]bool{"op-1": true}}
	if r := review(t, f, operator, admissionv1.Create, withOperation("op-1")); !r.Allowed {
		t.Fatalf("open operation: %+v, want allowed", r)
	}
	want := Request{Operation: "op-1", Group: "traefik.io", Resource: "middlewares", Namespace: "env", Name: "web", UID: "object-uid-1"}
	if len(f.asked) != 1 || f.asked[0] != want {
		t.Errorf("the fence was asked %+v, want %+v", f.asked, want)
	}
	// An empty operation is refused before the fence is asked, even by a fence that would
	// admit it.
	f.open[""] = true
	for name, object := range map[string]string{
		"aborted operation": withOperation("op-aborted"),
		"no operation":      `{"metadata":{"name":"web","uid":"object-uid-1"}}`,
		"unreadable object": `[1]`,
	} {
		r := review(t, f, operator, admissionv1.Create, object)
		if r.Allowed || r.Result == nil || r.Result.Code != http.StatusForbidden || len(r.AuditAnnotations) != 0 {
			t.Errorf("%s: %+v, want denied with 403 and no annotation", name, r)
		}
	}
	before := len(f.asked)
	if r := review(t, f, "someone", admissionv1.Create, withOperation("op-aborted")); !r.Allowed {
		t.Errorf("another user's CREATE with a copied operation: %+v, want allowed (told apart by its audit user)", r)
	}
	if len(f.asked) != before {
		t.Errorf("the fence was asked about another user's CREATE: %+v", f.asked[before:])
	}
}

// A dry run stores nothing: the fence, a write to the journal, is not run for it.
func TestTheWebhookLeavesTheJournalAloneOnADryRun(t *testing.T) {
	f := &fakeFence{open: map[string]bool{}}
	if r := reviewOf(t, f, operator, admissionv1.Create, withOperation("op-1"), true); !r.Allowed || len(f.asked) != 0 {
		t.Errorf("dry run: %+v, fence asked %+v, want allowed without the fence", r, f.asked)
	}
}

func TestTheWebhookNeedsTheOperatorAndAFence(t *testing.T) {
	if _, err := Handler(Config{Fence: &fakeFence{}}); err == nil {
		t.Error("a webhook without the operator's username was built")
	}
	if _, err := Handler(Config{Operator: operator}); err == nil {
		t.Error("a webhook without a fence was built")
	}
}

func TestTheWebhookRefusesWhatIsNotAReview(t *testing.T) {
	h, err := Handler(Config{Operator: operator, Fence: &fakeFence{}})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{}`))))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("a review without a request: status %d, want 400", rec.Code)
	}
}
