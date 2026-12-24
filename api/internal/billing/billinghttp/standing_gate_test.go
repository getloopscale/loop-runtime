// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package billinghttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/billing/standing"
)

type gateStanding struct {
	st  standing.Standing
	err error
}

func (f gateStanding) AccountStanding(context.Context, string) (standing.Standing, error) {
	return f.st, f.err
}

func serveStandingGate(t *testing.T, source standing.Source, upgradeURL string) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	reached := false
	gate := RequireStanding(source, func(*http.Request) string { return "tn-1" }, upgradeURL, nil)
	rec := httptest.NewRecorder()
	gate(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true })).
		ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/builds", nil))
	return rec, reached
}

// A suspended Account gets 402 ACCOUNT_SUSPENDED, which says why, since when and where to
// pay, and the operation never runs.
func TestRequireStandingRefusesASuspendedAccount(t *testing.T) {
	ended := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	rec, reached := serveStandingGate(t, gateStanding{st: standing.Standing{
		State: standing.Suspended, Plan: "pro", GraceEndsAt: ended,
	}}, "https://app.example.test/billing")

	if reached {
		t.Fatal("the operation ran for a suspended account")
	}
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, rec.Body.String())
	}
	want := map[string]any{
		"code": "ACCOUNT_SUSPENDED", "plan": "pro", "state": "suspended",
		"grace_ended_at": "2026-12-15T10:00:00Z", "upgrade_url": "https://app.example.test/billing",
	}
	for k, v := range want {
		if body[k] != v {
			t.Errorf("%s = %v, want %v", k, body[k], v)
		}
	}
	msg, _ := body["message"].(string)
	for _, part := range []string{"Pro plan", "2026-12-15", "https://app.example.test/billing"} {
		if !strings.Contains(msg, part) {
			t.Errorf("message %q does not name %q", msg, part)
		}
	}
}

// An Account in its grace period, or in good standing, or lapsed to Starter, is not refused
// here: Stripe is still retrying, and the plan gates hold a lapsed Account to Starter.
func TestRequireStandingLetsEveryOtherStandingThrough(t *testing.T) {
	for _, state := range []standing.State{standing.Good, standing.Grace, standing.Lapsed} {
		rec, reached := serveStandingGate(t, gateStanding{st: standing.Standing{State: state, Plan: "pro"}}, "/billing")
		if !reached || rec.Code != http.StatusOK {
			t.Errorf("%s: reached=%t status=%d; want the operation to run", state, reached, rec.Code)
		}
	}
}

// A standing that cannot be read refuses the request: a guess would let a suspended
// Account deploy, or refuse one that pays.
func TestRequireStandingRefusesWhenTheStandingIsUnreadable(t *testing.T) {
	rec, reached := serveStandingGate(t, gateStanding{err: errors.New("connection refused")}, "/billing")

	if reached {
		t.Fatal("the operation ran with an unreadable standing")
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

// Without an absolute billing address the message points to the billing page, which the
// dashboard links and the CLI resolves against its dashboard URL.
func TestAccountSuspendedMessageWithARelativeBillingPath(t *testing.T) {
	msg := AccountSuspendedMessage(standing.Standing{State: standing.Suspended, Plan: "team",
		GraceEndsAt: time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)}, "/billing")

	if !strings.Contains(msg, "billing page") || strings.Contains(msg, "/billing ") {
		t.Fatalf("message = %q; want it to name the billing page and no relative path", msg)
	}
}

// The 402 and GET /api/v1/billing/standing write the same instant the same way: a client
// that compares the two, or keys a notice on the date, sees one deadline.
func TestTheRefusalAndTheStandingWriteTheSameDeadline(t *testing.T) {
	st := standing.Standing{State: standing.Suspended, Plan: "pro",
		GraceEndsAt: time.Date(2026, 12, 15, 10, 0, 0, 987654000, time.UTC)}
	rec, _ := serveStandingGate(t, gateStanding{st: st}, "/billing")
	var refusal struct {
		GraceEndedAt string `json:"grace_ended_at"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &refusal); err != nil {
		t.Fatalf("refusal is not JSON: %v", err)
	}
	answer, err := json.Marshal(standingResponse(st))
	if err != nil {
		t.Fatal(err)
	}
	var read struct {
		GraceEndsAt string `json:"grace_ends_at"`
	}
	if err := json.Unmarshal(answer, &read); err != nil {
		t.Fatal(err)
	}
	if refusal.GraceEndedAt != "2026-12-15T10:00:00.987654Z" || refusal.GraceEndedAt != read.GraceEndsAt {
		t.Fatalf("the 402 says the grace period ended %q and the standing says it ends %q", refusal.GraceEndedAt, read.GraceEndsAt)
	}
}
