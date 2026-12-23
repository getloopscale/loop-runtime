// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

func auditFile(t *testing.T, lines ...string) barrier.ScannedAuditLog {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audit.log")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return barrier.ScannedAuditLog{Source: barrier.AuditFile{Path: path}}
}

const (
	receivedA = `{"auditID":"a1","stage":"RequestReceived","verb":"create","user":{"username":"op"},"objectRef":{"resource":"configmaps","namespace":"n","name":"c"}}`
	completeA = `{"auditID":"a1","stage":"ResponseComplete","verb":"create","user":{"username":"op"},"objectRef":{"resource":"configmaps","namespace":"n","name":"c"},"responseStatus":{"code":201}}`
	// The controller's request: the annotation is on the stages after admission only.
	receivedB = `{"auditID":"b1","stage":"RequestReceived","verb":"create","user":{"username":"cm"},"objectRef":{"apiGroup":"cert-manager.io","resource":"certificaterequests","namespace":"n","name":"r"}}`
	completeB = `{"auditID":"b1","stage":"ResponseComplete","verb":"create","user":{"username":"cm"},"objectRef":{"apiGroup":"cert-manager.io","resource":"certificaterequests","namespace":"n","name":"r"},"responseStatus":{"code":409},"annotations":{"barrier.example/attempt-7":"x"}}`
)

// A file source answers by Audit-ID and by annotation key, every stage of the request
// included, decoded alike.
func TestAuditFileFindsTheEventsOfARequest(t *testing.T) {
	ctx := context.Background()
	log := auditFile(t, receivedA, receivedB, completeA, completeB)
	events, err := log.Events(ctx, "a1")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[1].Stage != barrier.StageResponseComplete || events[1].Code != 201 || events[1].User != "op" || events[1].Resource != "configmaps" {
		t.Fatalf("events of a1: %+v", events)
	}
	annotated, err := log.Annotated(ctx, "barrier.example/attempt-7")
	if err != nil {
		t.Fatal(err)
	}
	if len(annotated) != 2 || annotated[0].Stage != barrier.StageRequestReceived || annotated[1].Code != 409 || annotated[1].APIGroup != "cert-manager.io" {
		t.Fatalf("events annotated attempt-7: %+v", annotated)
	}
}

// Nothing found is an empty answer, which keeps the attempt pending; a source that cannot be
// read, or a matching line that is not an audit event, is an error, never an empty answer.
func TestAuditFileFailsClosed(t *testing.T) {
	ctx := context.Background()
	if events, err := auditFile(t, receivedA).Events(ctx, "zz"); err != nil || len(events) != 0 {
		t.Fatalf("an Audit-ID the log does not hold: %v, %v", events, err)
	}
	missing := barrier.ScannedAuditLog{Source: barrier.AuditFile{Path: filepath.Join(t.TempDir(), "absent.log")}}
	if _, err := missing.Events(ctx, "a1"); err == nil {
		t.Fatal("a missing audit log answered as an empty one")
	}
	if _, err := auditFile(t, receivedA, `{"auditID":"a1",`).Events(ctx, "a1"); err == nil {
		t.Fatal("a line holding the Audit-ID that is not an event was skipped")
	}
	if _, err := auditFile(t, `{"auditID":"a1"}`).Events(ctx, "a1"); err == nil {
		t.Fatal("an event without a stage was taken for an audit event")
	}
	if _, err := auditFile(t, receivedA).Events(ctx, ""); err == nil {
		t.Fatal("an empty Audit-ID matched every line")
	}
	if _, err := auditFile(t, receivedA).Annotated(ctx, ""); err == nil {
		t.Fatal("an empty annotation key matched every line")
	}
}

// A request made by impersonation is the impersonated user's: that is the user the barrier
// fenced and the attempt names.
func TestAuditEventOfAnImpersonatedRequestIsTheImpersonatedUsers(t *testing.T) {
	ev, err := barrier.DecodeAuditEvent([]byte(`{"auditID":"i1","stage":"ResponseComplete","user":{"username":"kubernetes-admin"},"impersonatedUser":{"username":"operator"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev.User != "operator" {
		t.Fatalf("the impersonated request is %q's", ev.User)
	}
}

// The API server rotates its log file (100 MiB by default): the events of a request may be
// in a rotated file, which the source reads as well.
func TestAuditFileReadsTheRotatedFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "audit-2026-12-23T05-00-00.000.log"), []byte(completeA+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "audit.log"), []byte(receivedB+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	log := barrier.ScannedAuditLog{Source: barrier.AuditFile{Path: filepath.Join(dir, "audit.log")}}
	events, err := log.Events(context.Background(), "a1")
	if err != nil || len(events) != 1 || events[0].Code != 201 {
		t.Fatalf("the events of a1 in the rotated file: %+v, %v", events, err)
	}
}
