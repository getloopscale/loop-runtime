// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var gvkServiceTest = schema.GroupVersionKind{Version: "v1", Kind: "Service"}

// testIdentity is the username the operator's requests are authenticated as in these tests.
const testIdentity = "system:serviceaccount:loop-runtime-system:cell-operator"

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
		Namespace: op.Ref.Namespace, Name: op.Ref.Name, Code: code, User: testIdentity}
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
		j, err := judge(op, nil, events, testIdentity)
		if err != nil {
			t.Fatal(err)
		}
		if j.ended {
			t.Errorf("a CREATE an hour old with events %v ended (%s); only evidence ends it", events, j.reason)
		}
	}
	// A clone of the object without the operation's annotation proves nothing about it.
	if j, _ := judge(op, liveService("u-9", "3", "another-op"), nil, testIdentity); j.ended {
		t.Errorf("an object without the operation's annotation ended the CREATE: %s", j.reason)
	}
}

// Codex, inverse case on #1074: the CREATE was stored (201), its answer lost, and the object
// deleted before the recovery read it. The old code required an error code to end it, so the
// operation stayed open for good.
func TestCreateAnsweredWithSuccessEndsEvenWhenTheObjectIsGone(t *testing.T) {
	op := createOp()
	j, err := judge(op, nil, []AuditEvent{event(op, "RequestReceived", 0), event(op, StageResponseComplete, 201)}, testIdentity)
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
		j, err := judge(op, nil, []AuditEvent{event(op, c.stage, c.code)}, testIdentity)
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
		if _, err := judge(op, nil, events, testIdentity); !errors.Is(err, ErrContradictoryEvidence) {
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
		j, err := judge(op, c.live, nil, testIdentity)
		if err != nil {
			t.Fatal(err)
		}
		if j.ended != c.ended {
			t.Errorf("%s: ended=%v, want %v (%s%s)", c.name, j.ended, c.ended, j.reason, j.missing)
		}
	}
	// At the version read, a no-op apply answered 200 without moving it.
	if j, _ := judge(op, liveService("u-1", "7", ""), []AuditEvent{event(op, StageResponseComplete, 200)}, testIdentity); !j.ended {
		t.Errorf("an apply answered 200 stayed open: %s", j.missing)
	}
}

func TestOpenOperationsNameWhatIsMissing(t *testing.T) {
	err := indeterminate([]OpenOperation{{Operation: createOp(), Missing: "no object evidence and no terminal audit event"}})
	if !errors.Is(err, ErrIndeterminate) || !strings.Contains(err.Error(), "op-create") || !strings.Contains(err.Error(), "no terminal audit event") {
		t.Errorf("diagnostic %q does not name the operation and what it lacks", err)
	}
}

// Codex on #1074: a CREATE whose answer was lost, whose object was then deleted and replaced
// by a clone carrying the copied operation annotation, was recorded as the clone's UID, and
// the next prune could delete the clone. Only the UID the audit log shows the CREATE stored
// binds an object to it.
func TestCreateIsBoundOnlyToTheUIDTheAuditLogShowsItStored(t *testing.T) {
	op := createOp()
	created := func(uid string) []AuditEvent {
		ev := event(op, StageResponseComplete, 201)
		ev.ObjectUID = typesUID(uid)
		return []AuditEvent{ev}
	}
	live := liveService("u-live", "3", op.ID)
	cases := []struct {
		name   string
		events []AuditEvent
		ended  bool
		bound  string
	}{
		{"annotation alone", nil, false, ""},
		{"audit shows the live UID", created("u-live"), true, "u-live"},
		{"audit shows another UID: the live object is a clone", created("u-original"), true, "u-original"},
		{"audit without any UID: the identity of what it stored is indeterminate", created(""), false, ""},
	}
	for _, c := range cases {
		j, err := judge(op, live, c.events, testIdentity)
		if err != nil {
			t.Fatal(err)
		}
		if j.ended != c.ended || string(j.bound) != c.bound {
			t.Errorf("%s: ended=%v bound=%q, want %v and %q (%s%s)", c.name, j.ended, j.bound, c.ended, c.bound, j.reason, j.missing)
		}
	}

	// Through Resolve: the clone is never recorded.
	ctx := context.Background()
	a, c := pruneFixture(t, []child{{gvk: gvkServiceTest, name: "web", uid: "u-clone", labelled: true, revision: "1", op: op.ID}}, nil)
	op.Generation, op.Revision = 1, 10
	if err := a.Journal.Begin(ctx, op); err != nil {
		t.Fatal(err)
	}
	a.Audit = staticAudit{op.ID: created("u-original")}
	if _, err := a.Resolve(ctx); err != nil {
		t.Fatal(err)
	}
	inv, err := a.Journal.Inventory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(inv) != 0 {
		t.Errorf("the recovery recorded %v for a clone", inv)
	}
	residues, err := a.Prune(ctx, "env", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(residues) != 1 {
		t.Errorf("residues %v, want the clone", residues)
	}
	still := &unstructured.Unstructured{}
	still.SetGroupVersionKind(gvkServiceTest)
	if err := c.Get(ctx, client.ObjectKey{Namespace: "env", Name: "web"}, still); err != nil {
		t.Errorf("the clone was deleted: %v", err)
	}
}
