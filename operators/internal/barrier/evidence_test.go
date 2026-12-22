// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier

import (
	"errors"
	"testing"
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
