// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"errors"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var gvkServiceTest = schema.GroupVersionKind{Version: "v1", Kind: "Service"}

func createOp() Operation {
	return Operation{
		ID: "op-create", Kind: OpCreate, Resource: "services",
		Ref: ObjectRef{GVK: gvkServiceTest, Namespace: "env", Name: "web"},
		// Recorded an hour ago: age is never evidence.
		Started: time.Now().Add(-time.Hour),
	}
}

func applyOp() Operation {
	return Operation{
		ID: "op-apply", Kind: OpApply, Resource: "services",
		Ref:     ObjectRef{GVK: gvkServiceTest, Namespace: "env", Name: "web", UID: "u-1", ResourceVersion: "7"},
		Started: time.Now().Add(-time.Hour),
	}
}

func event(op Operation, stage string, code int) AuditEvent {
	verb := map[OpKind]string{OpCreate: "create", OpApply: "patch", OpPatch: "patch", OpDelete: "delete"}[op.Kind]
	return AuditEvent{AuditID: op.ID, Stage: stage, Verb: verb, APIGroup: op.Ref.GVK.Group, Resource: op.Resource,
		Namespace: op.Ref.Namespace, Name: op.Ref.Name, Code: code}
}

func liveService(uid, rv, operation string) *unstructured.Unstructured {
	u := service()
	u.SetUID("")
	u.SetUID(typesUID(uid))
	u.SetResourceVersion(rv)
	if operation != "" {
		u.SetAnnotations(map[string]string{AnnotationOperation: operation})
	}
	return u
}

// Codex counterexample 1 on #1074: a CREATE recorded, then held (a suspended process, a slow
// webhook) longer than any fixed bound, ended in the old code by age alone while the request
// could still reach storage. No age ends an operation.
func TestOperationWithoutEvidenceStaysOpenWhateverItsAge(t *testing.T) {
	op := createOp()
	for _, events := range [][]AuditEvent{nil, {event(op, "RequestReceived", 0)}} {
		j, err := judge(op, nil, events)
		if err != nil {
			t.Fatal(err)
		}
		if j.ended {
			t.Errorf("a CREATE an hour old with events %v ended (%s); only evidence ends it", events, j.reason)
		}
	}
	// A clone of the object without the operation's annotation proves nothing about it.
	if j, _ := judge(op, liveService("u-9", "3", "another-op"), nil); j.ended {
		t.Errorf("an object without the operation's annotation ended the CREATE: %s", j.reason)
	}
}

// Codex, inverse case on #1074: the CREATE was stored (201), its answer lost, and the object
// deleted before the recovery read it. The old code required an error code to end it, so the
// operation stayed open for good.
func TestCreateAnsweredWithSuccessEndsEvenWhenTheObjectIsGone(t *testing.T) {
	op := createOp()
	j, err := judge(op, nil, []AuditEvent{event(op, "RequestReceived", 0), event(op, StageResponseComplete, 201)})
	if err != nil {
		t.Fatal(err)
	}
	if !j.ended || !j.stored {
		t.Errorf("a CREATE the audit log shows as 201 is ended=%v stored=%v (%s), want ended and stored", j.ended, j.stored, j.missing)
	}
}

func TestOnlyDefiniteAnswersEndAnOperation(t *testing.T) {
	op := createOp()
	cases := []struct {
		stage string
		code  int
		ended bool
	}{
		{StageResponseComplete, 409, true},
		{StageResponseComplete, 422, true},
		{StageResponseComplete, 403, true},
		{StageResponseComplete, 504, false},
		{StageResponseComplete, 500, false},
		{StageResponseComplete, 503, false},
		{StagePanic, 500, false},
	}
	for _, c := range cases {
		j, err := judge(op, nil, []AuditEvent{event(op, c.stage, c.code)})
		if err != nil {
			t.Fatal(err)
		}
		if j.ended != c.ended {
			t.Errorf("%s %d: ended=%v, want %v (%s%s)", c.stage, c.code, j.ended, c.ended, j.reason, j.missing)
		}
	}
}

func TestEvidenceOfAnotherRequestIsRefused(t *testing.T) {
	op := createOp()
	other := event(op, StageResponseComplete, 201)
	other.Name = "web-2"
	patch := event(op, StageResponseComplete, 200)
	patch.Verb = "patch"
	cases := map[string][]AuditEvent{
		"another object":                {other},
		"another verb":                  {patch},
		"two ends for one sent request": {event(op, StageResponseComplete, 429), event(op, StageResponseComplete, 201)},
		"an event of another operation": {{AuditID: "op-x", Stage: StageResponseComplete, Verb: "create", Resource: "services", Namespace: "env", Name: "web", Code: 201}},
	}
	for name, events := range cases {
		if _, err := judge(op, nil, events); !errors.Is(err, ErrContradictoryEvidence) {
			t.Errorf("%s: err = %v, want ErrContradictoryEvidence", name, err)
		}
	}
}

// A conditional write can only land on the object version it read. Once the object is gone,
// replaced or past that version, nothing it sent can change anything.
func TestConditionalWriteEndsWhenItsPreconditionCanNoLongerHold(t *testing.T) {
	op := applyOp()
	cases := []struct {
		name  string
		live  *unstructured.Unstructured
		ended bool
	}{
		{"object gone", nil, true},
		{"object replaced", liveService("u-2", "7", ""), true},
		{"object moved on", liveService("u-1", "8", ""), true},
		{"object still at the version read", liveService("u-1", "7", ""), false},
	}
	for _, c := range cases {
		j, err := judge(op, c.live, nil)
		if err != nil {
			t.Fatal(err)
		}
		if j.ended != c.ended {
			t.Errorf("%s: ended=%v, want %v (%s%s)", c.name, j.ended, c.ended, j.reason, j.missing)
		}
	}
	// At the version read, a no-op apply answered 200 without moving it.
	if j, _ := judge(op, liveService("u-1", "7", ""), []AuditEvent{event(op, StageResponseComplete, 200)}); !j.ended {
		t.Errorf("an apply answered 200 stayed open: %s", j.missing)
	}
}

func TestOpenOperationsNameWhatIsMissing(t *testing.T) {
	err := indeterminate([]OpenOperation{{Operation: createOp(), Missing: "no object evidence and no terminal audit event"}})
	if !errors.Is(err, ErrIndeterminate) || !strings.Contains(err.Error(), "op-create") || !strings.Contains(err.Error(), "no terminal audit event") {
		t.Errorf("diagnostic %q does not name the operation and what it lacks", err)
	}
}
