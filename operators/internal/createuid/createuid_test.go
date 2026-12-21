// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package createuid

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

func review(t *testing.T, op admissionv1.Operation, object string) *admissionv1.AdmissionResponse {
	t.Helper()
	in := admissionv1.AdmissionReview{Request: &admissionv1.AdmissionRequest{
		UID: types.UID("review-uid"), Operation: op, Object: runtime.RawExtension{Raw: []byte(object)},
	}}
	in.APIVersion, in.Kind = "admission.k8s.io/v1", "AdmissionReview"
	body, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	out := admissionv1.AdmissionReview{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Response
}

// A CREATE is allowed and answered with the UID of the object in the request, never the UID
// of the review. Other operations, and an object without a UID, get no annotation, and
// nothing is ever refused.
func TestTheWebhookNamesTheUIDOfTheCreatedObject(t *testing.T) {
	r := review(t, admissionv1.Create, `{"metadata":{"name":"web","uid":"object-uid-1"}}`)
	if !r.Allowed || r.UID != "review-uid" || r.AuditAnnotations[annotationKey] != "object-uid-1" {
		t.Errorf("create: %+v, want allowed, the review's UID and the object's UID annotated", r)
	}
	for name, got := range map[string]*admissionv1.AdmissionResponse{
		"update":         review(t, admissionv1.Update, `{"metadata":{"name":"web","uid":"object-uid-1"}}`),
		"create, no uid": review(t, admissionv1.Create, `{"metadata":{"name":"web"}}`),
		"create, broken": review(t, admissionv1.Create, `[1]`),
	} {
		if !got.Allowed || len(got.AuditAnnotations) != 0 {
			t.Errorf("%s: %+v, want allowed with no annotation", name, got)
		}
	}
	if AuditAnnotation != "create-uid.runtime.getloopscale.com/object-uid" {
		t.Errorf("audit annotation key %q", AuditAnnotation)
	}
}

func TestTheWebhookRefusesWhatIsNotAReview(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{}`))))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("a review without a request: status %d, want 400", rec.Code)
	}
}
