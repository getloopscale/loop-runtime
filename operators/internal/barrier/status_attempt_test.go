// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier

import (
	"errors"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

// statusRequest is the operator's write of a release, as the API server sends it to the
// barrier: to subresource, by operation.
func statusRequest(operation admissionv1.Operation, subresource string) *admissionv1.AdmissionRequest {
	obj := []byte(`{"metadata":{"name":"environment","uid":"u1","resourceVersion":"7"}}`)
	return &admissionv1.AdmissionRequest{
		UID: types.UID("req-1"), Operation: operation, Namespace: "env", SubResource: subresource,
		Resource:  metav1.GroupVersionResource{Group: "runtime.getloopscale.com", Version: "v1", Resource: "environmentreleases"},
		UserInfo:  authenticationv1.UserInfo{Username: "operator"},
		Object:    runtime.RawExtension{Raw: obj},
		OldObject: runtime.RawExtension{Raw: obj},
		Options:   runtime.RawExtension{Raw: []byte(`{"fieldManager":"` + FieldManager(1, "a1") + `"}`)},
	}
}

// A status write is an update attempt of its object's status: the attempt says so, and is
// conditional on the version it follows. A status write that is not an update, and a write of
// any other subresource, are refused.
func TestAttemptOfTakesTheStatusSubresourceOnly(t *testing.T) {
	a, err := AttemptOf(statusRequest(admissionv1.Update, "status"))
	if err != nil {
		t.Fatalf("an update of the status: %v", err)
	}
	if a.Subresource != "status" || a.Verb != VerbUpdate || a.ResourceVersion != "7" || a.UID != "u1" {
		t.Errorf("attempt %+v, want an update of the status of u1 at resourceVersion 7", a)
	}
	if a, err := AttemptOf(statusRequest(admissionv1.Update, "")); err != nil || a.Subresource != "" {
		t.Errorf("an update of the object: %+v, %v; want an attempt with no subresource", a, err)
	}
	for _, tc := range []struct {
		name        string
		operation   admissionv1.Operation
		subresource string
	}{
		{"a create of the status", admissionv1.Create, "status"},
		{"an update of the scale", admissionv1.Update, "scale"},
		{"an update of another subresource", admissionv1.Update, "approval"},
	} {
		if a, err := AttemptOf(statusRequest(tc.operation, tc.subresource)); err == nil {
			t.Errorf("%s: attempt %+v, want a refusal", tc.name, a)
		}
	}
}

// The audit log ends a status attempt with the events of a status request only: an event of
// the object itself under the same Audit-ID contradicts it, as does a status event for an
// attempt of the object.
func TestAuditEvidenceOfAStatusAttemptIsOfTheStatus(t *testing.T) {
	status := Attempt{ID: "a1", Writer: "operator", Verb: VerbUpdate, Group: "runtime.getloopscale.com", Version: "v1",
		Resource: "environmentreleases", Subresource: "status", Namespace: "env", Name: "environment", UID: "u1", ResourceVersion: "7"}
	event := func(subresource string) AuditEvent {
		return AuditEvent{AuditID: "a1", Stage: StageResponseComplete, Verb: "patch", APIGroup: status.Group, Resource: status.Resource,
			Subresource: subresource, Namespace: "env", Name: "environment", Code: 200, User: "operator",
			Annotations: map[string]string{AuditAnnotation: "a1"}}
	}
	if ev, ok, err := FromAudit(status, []AuditEvent{event("status")}); err != nil || !ok {
		t.Errorf("the status request's end: %s, %v, %v; want evidence", ev, ok, err)
	}
	if _, _, err := FromAudit(status, []AuditEvent{event("")}); !errors.Is(err, ErrContradictoryEvidence) {
		t.Errorf("an event of the object for a status attempt: %v; want %v", err, ErrContradictoryEvidence)
	}
	object := status
	object.Subresource = ""
	if _, _, err := FromAudit(object, []AuditEvent{event("status")}); !errors.Is(err, ErrContradictoryEvidence) {
		t.Errorf("a status event for an attempt of the object: %v; want %v", err, ErrContradictoryEvidence)
	}
}
