// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/createuid"
)

// createdAt is the ResponseComplete event of a CREATE as EKS logs it for ConfigMaps, Secrets
// and custom resources: level Metadata, no response body, the webhook's audit annotation.
func createdAt(op Operation, uid string) AuditEvent {
	ev := event(op, StageResponseComplete, 201)
	if uid != "" {
		ev.Annotations = map[string]string{createuid.AuditAnnotation: uid}
	}
	return ev
}

// Codex, third review of #1074: EKS's published audit policy logs a CREATE of a ConfigMap,
// a Secret or any custom resource at level Metadata, without the response body that held the
// UID. The webhook's audit annotation names it instead; an event of another user, or whose
// annotation and body disagree, binds nothing.
func TestACreateIsBoundByTheWebhookAnnotationOfTheOperatorsOwnRequest(t *testing.T) {
	op := createOp()
	live := liveService("u-live", "3", op.ID)
	j, err := judge(op, live, []AuditEvent{createdAt(op, "u-live")}, testIdentity)
	if err != nil || !j.ended || j.bound != "u-live" {
		t.Errorf("annotated 201: ended=%v bound=%q err=%v, want ended and bound to u-live (%s%s)", j.ended, j.bound, err, j.reason, j.missing)
	}

	other := createdAt(op, "u-live")
	other.User = "system:serviceaccount:tenant:someone"
	if j, err := judge(op, live, []AuditEvent{other}, testIdentity); !errors.Is(err, ErrContradictoryEvidence) || j.bound != "" {
		t.Errorf("the event of another user: bound=%q err=%v, want contradictory evidence", j.bound, err)
	}

	both := createdAt(op, "u-live")
	both.ObjectUID = "u-other"
	if _, err := judge(op, live, []AuditEvent{both}, testIdentity); !errors.Is(err, ErrContradictoryEvidence) {
		t.Errorf("annotation and body name different UIDs: err=%v, want contradictory evidence", err)
	}

	if j, _ := judge(op, live, []AuditEvent{createdAt(op, "u-live")}, ""); j.bound != "" {
		t.Errorf("no operator identity configured: bound=%q, want nothing bound", j.bound)
	}
}

// A CREATE the audit log shows stored, with no UID anywhere (the webhook was down, say),
// while an object holds the name: which object it stored is unknown. The CREATE stays open,
// the diagnosis is kept in the journal, and absence is not confirmed. Once the name is free,
// what the CREATE stored is gone, and it ends.
func TestAStoredCreateWithoutItsUIDStaysOpenWithItsDiagnosis(t *testing.T) {
	ctx := context.Background()
	op := createOp()
	j, err := judge(op, liveService("u-live", "3", op.ID), []AuditEvent{createdAt(op, "")}, testIdentity)
	if err != nil || j.ended || !strings.Contains(j.missing, "identity") {
		t.Errorf("201 without a UID, object live: ended=%v missing=%q err=%v, want open on an indeterminate identity", j.ended, j.missing, err)
	}
	if j, err := judge(op, nil, []AuditEvent{createdAt(op, "")}, testIdentity); err != nil || !j.ended {
		t.Errorf("201 without a UID, name free: ended=%v err=%v, want ended", j.ended, err)
	}

	a, _ := pruneFixture(t, []child{{gvk: gvkServiceTest, name: "web", uid: "u-live", labelled: true, revision: "10", op: op.ID}}, nil)
	op.Generation, op.Revision = 1, 10
	if err := a.Journal.Begin(ctx, op); err != nil {
		t.Fatal(err)
	}
	a.Audit = staticAudit{op.ID: []AuditEvent{createdAt(op, "")}}
	open, err := a.Resolve(ctx)
	if err != nil || len(open) != 1 {
		t.Fatalf("open %v err %v, want the CREATE", open, err)
	}
	diagnosis, ok, err := a.Journal.Diagnosis(ctx, op.ID)
	if err != nil || !ok || !strings.Contains(diagnosis, "identity") {
		t.Errorf("diagnosis %q (recorded %v, err %v), want the indeterminate identity kept", diagnosis, ok, err)
	}
	if err := a.Journal.Close(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if absent, _, err := a.ConfirmAbsence(ctx, "env"); absent || !errors.Is(err, ErrIndeterminate) {
		t.Errorf("absent=%v err=%v, want indeterminate", absent, err)
	}
}
