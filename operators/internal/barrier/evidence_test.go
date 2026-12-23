// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier

import (
	"errors"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

func auditOf(a Attempt, stage string, code int, annotated bool) AuditEvent {
	ev := AuditEvent{AuditID: a.ID, Stage: stage, Verb: "create", Resource: a.Resource, Namespace: a.Namespace,
		Name: a.Name, Code: code, User: a.Writer}
	if annotated {
		ev.Annotations = map[string]string{AuditAnnotation: a.ID}
	}
	return ev
}

// The audit log ends an attempt only with one definite, matching end that names the attempt
// the barrier admitted.
func TestAuditEvidenceNeedsOneDefiniteEndOfThisAttempt(t *testing.T) {
	a := Attempt{ID: "a1", Writer: "operator", Verb: VerbCreate, Version: "v1", Resource: "configmaps", Namespace: "env", Name: "cm", UID: "u1"}
	received := auditOf(a, StageRequestReceived, 0, false)
	received.Name = "" // a CREATE is not decoded yet when it is received
	other := auditOf(a, StageResponseComplete, 201, true)
	other.User = "someone"
	cases := []struct {
		name      string
		events    []AuditEvent
		evidence  bool
		contradic bool
	}{
		{"stored and named", []AuditEvent{received, auditOf(a, StageResponseComplete, 201, true)}, true, false},
		{"refused", []AuditEvent{received, auditOf(a, StageResponseComplete, 409, true)}, true, false},
		{"only received", []AuditEvent{received}, false, false},
		{"504", []AuditEvent{received, auditOf(a, StageResponseComplete, 504, true)}, false, false},
		{"408", []AuditEvent{received, auditOf(a, StageResponseComplete, 408, true)}, false, false},
		{"panic", []AuditEvent{received, auditOf(a, StagePanic, 500, true)}, false, false},
		{"stored without the barrier's annotation", []AuditEvent{auditOf(a, StageResponseComplete, 201, false)}, false, false},
		{"two ends", []AuditEvent{auditOf(a, StageResponseComplete, 201, true), auditOf(a, StageResponseComplete, 201, true)}, false, true},
		{"another writer", []AuditEvent{other}, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev, ok, err := FromAudit(a, tc.events)
			if tc.contradic != errors.Is(err, ErrContradictoryEvidence) {
				t.Fatalf("error %v, want contradiction %v", err, tc.contradic)
			}
			if ok != tc.evidence {
				t.Fatalf("evidence %v (%s), want %v", ok, ev, tc.evidence)
			}
		})
	}
}

// A controller's attempt ends on the audit log only through the one request the controllers'
// webhook annotated with it: every event of that request must match the attempt, and its
// definite end must name the attempt, whatever its code.
func TestControllerAuditEvidenceNeedsTheRequestThatNamesIt(t *testing.T) {
	a := Attempt{ID: "admission-uid", Writer: "cert-manager", Verb: VerbCreate, Version: "v1", Resource: "secrets",
		Namespace: "env", Name: "tls-r1", UID: "u1", Controller: true}
	event := func(auditID, stage, verb string, code int, annotated bool) AuditEvent {
		ev := AuditEvent{AuditID: auditID, Stage: stage, Verb: verb, Resource: a.Resource, Namespace: a.Namespace,
			Name: a.Name, Code: code, User: a.Writer}
		if annotated {
			ev.Annotations = map[string]string{ControllerAuditAnnotation(a.ID): a.ID}
		}
		return ev
	}
	received := event("req-1", StageRequestReceived, "create", 0, false)
	generated := event("req-1", StageResponseComplete, "create", 201, true)
	generated.Name = ""
	otherUser := event("req-1", StageResponseComplete, "create", 201, true)
	otherUser.User = "someone"
	otherName := event("req-1", StageResponseComplete, "create", 201, true)
	otherName.Name = "tls-r2"
	otherAttempt := event("req-1", StageResponseComplete, "create", 201, false)
	otherAttempt.Annotations = map[string]string{ControllerAuditAnnotation(a.ID): "another-admission"}
	update := a
	update.Verb, update.ResourceVersion = VerbUpdate, "7"
	updated := event("req-1", StageResponseComplete, "patch", 200, true)
	unnamedUpdate := updated
	unnamedUpdate.Name = ""
	cases := []struct {
		name      string
		events    []AuditEvent
		evidence  bool
		contradic bool
	}{
		{"stored", []AuditEvent{received, event("req-1", StageResponseComplete, "create", 201, true)}, true, false},
		{"refused after admission", []AuditEvent{received, event("req-1", StageResponseComplete, "create", 409, true)}, true, false},
		{"an apply that created", []AuditEvent{event("req-1", StageResponseComplete, "patch", 200, true)}, true, false},
		{"created under a generated name", []AuditEvent{received, generated}, true, false},
		{"refused without naming the attempt", []AuditEvent{received, event("req-1", StageResponseComplete, "create", 409, false)}, false, false},
		{"504", []AuditEvent{received, event("req-1", StageResponseComplete, "create", 504, true)}, false, false},
		{"not logged yet", nil, false, false},
		{"two requests", []AuditEvent{event("req-1", StageResponseComplete, "create", 201, true), event("req-2", StageRequestReceived, "create", 0, false)}, false, true},
		{"another writer", []AuditEvent{otherUser}, false, true},
		{"another name", []AuditEvent{otherName}, false, true},
		{"a delete", []AuditEvent{event("req-1", StageResponseComplete, "delete", 200, true)}, false, true},
		{"a PUT that created", []AuditEvent{event("req-1", StageResponseComplete, "update", 201, true)}, true, false},
		{"stored without naming the attempt", []AuditEvent{event("req-1", StageResponseComplete, "create", 201, false)}, false, false},
		{"the key names another admission", []AuditEvent{otherAttempt}, false, false},
	}
	updates := []struct {
		name      string
		events    []AuditEvent
		evidence  bool
		contradic bool
	}{
		{"an update that ended", []AuditEvent{updated}, true, false},
		{"an update of no name", []AuditEvent{unnamedUpdate}, false, true},
	}
	for _, tc := range updates {
		t.Run(tc.name, func(t *testing.T) {
			ev, ok, err := FromAudit(update, tc.events)
			if tc.contradic != errors.Is(err, ErrContradictoryEvidence) {
				t.Fatalf("error %v, want contradiction %v", err, tc.contradic)
			}
			if ok != tc.evidence {
				t.Fatalf("evidence %v (%s), want %v", ok, ev, tc.evidence)
			}
		})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev, ok, err := FromAudit(a, tc.events)
			if tc.contradic != errors.Is(err, ErrContradictoryEvidence) {
				t.Fatalf("error %v, want contradiction %v", err, tc.contradic)
			}
			if ok != tc.evidence {
				t.Fatalf("evidence %v (%s), want %v", ok, ev, tc.evidence)
			}
		})
	}
}

// A controller's attempt is found in the audit log under a key made of its admission UID. A UID
// that makes no valid annotation key would leave the attempt pending for good, so the write is
// refused instead; the API server's UUIDs make valid keys.
func TestControllerAttemptNeedsAUIDThatMakesAnAnnotationKey(t *testing.T) {
	request := func(uid string) *admissionv1.AdmissionRequest {
		return &admissionv1.AdmissionRequest{UID: types.UID(uid), Operation: admissionv1.Create, Namespace: "env",
			Resource: metav1.GroupVersionResource{Version: "v1", Resource: "secrets"},
			Object:   runtime.RawExtension{Raw: []byte(`{"metadata":{"name":"tls-r1","uid":"u1"}}`)}}
	}
	if _, err := ControllerAttemptOf(request("0f4c7a52-3d4e-4b8f-9c1a-2b6d8e0f1a3c")); err != nil {
		t.Fatalf("an admission UUID: %v", err)
	}
	if _, err := ControllerAttemptOf(request(strings.Repeat("u", 56))); err == nil {
		t.Fatal("a UID that makes a 64-character key name was admitted")
	}
}
