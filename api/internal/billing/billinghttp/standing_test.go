// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package billinghttp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/billing/standing"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
)

type fixedStanding struct {
	st     standing.Standing
	err    error
	tenant *string
}

func (f fixedStanding) AccountStanding(_ context.Context, tenantID string) (standing.Standing, error) {
	if f.tenant != nil {
		*f.tenant = tenantID
	}
	return f.st, f.err
}

func getStanding(h *BillingHandler) *httptest.ResponseRecorder {
	req := routestest.WithAuth(httptest.NewRequest(http.MethodGet, "/api/v1/billing/standing", nil), routestest.DefaultUserContext())
	rec := httptest.NewRecorder()
	h.Standing(rec, req)
	return rec
}

// A delinquent Account reads its standing and the date its grace period ends, for the
// tenant the caller is signed in to.
func TestStandingAnswersTheGracePeriodOfTheCallersAccount(t *testing.T) {
	var asked string
	end := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	h := NewBillingHandler(nil, nil).WithStanding(fixedStanding{
		st: standing.Standing{State: standing.Grace, Plan: "pro", GraceEndsAt: end}, tenant: &asked})

	rec := getStanding(h)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if want := `{"state":"grace","plan":"pro","grace_ends_at":"2026-12-15T10:00:00Z"}` + "\n"; rec.Body.String() != want {
		t.Fatalf("body = %s, want %s", rec.Body.String(), want)
	}
	if asked != routestest.DefaultUserContext().TenantID {
		t.Fatalf("standing read for tenant %q, want the caller's %q", asked, routestest.DefaultUserContext().TenantID)
	}
}

// An Account that is not delinquent has no grace period: the field is null, not a zero time.
func TestStandingOfAnAccountInGoodStandingHasNoGracePeriod(t *testing.T) {
	h := NewBillingHandler(nil, nil).WithStanding(fixedStanding{st: standing.Standing{State: standing.Good, Plan: "team"}})

	rec := getStanding(h)

	if want := `{"state":"good","plan":"team","grace_ends_at":null}` + "\n"; rec.Code != http.StatusOK || rec.Body.String() != want {
		t.Fatalf("status %d body %s, want 200 %s", rec.Code, rec.Body.String(), want)
	}
}

// A standing that cannot be read, or an API without one, is an error, never "good".
func TestStandingUnreadableIsAnError(t *testing.T) {
	for name, h := range map[string]*BillingHandler{
		"read fails": NewBillingHandler(nil, nil).WithStanding(fixedStanding{err: errors.New("connection refused")}),
		"no source":  NewBillingHandler(nil, nil),
	} {
		t.Run(name, func(t *testing.T) {
			if rec := getStanding(h); rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503 (%s)", rec.Code, rec.Body.String())
			}
		})
	}
}
