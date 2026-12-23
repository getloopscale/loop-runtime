// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenantprovisioning

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

var errBusy = errors.New("placement busy")

type fakePlacement struct {
	cell  string
	err   error
	asked bool
	// committed is set once fn returned without error: the placement transaction committed.
	committed bool
}

func (f *fakePlacement) AssignAndExecute(ctx context.Context, fn func(context.Context, string) error) error {
	f.asked = true
	if f.err != nil {
		return f.err
	}
	if err := fn(ctx, f.cell); err != nil {
		return err
	}
	f.committed = true
	return nil
}

// ensuredTenant is one EnsureTenant call, with whether the placement had committed by then.
type ensuredTenant struct {
	tenantID       string
	spec           ports.TenantCRSpec
	afterPlacement bool
}

type fakeTenantCRs struct {
	placement *fakePlacement
	err       error
	calls     []ensuredTenant
}

func (f *fakeTenantCRs) EnsureTenant(_ context.Context, tenantID string, spec ports.TenantCRSpec) error {
	committed := f.placement != nil && f.placement.committed
	f.calls = append(f.calls, ensuredTenant{tenantID: tenantID, spec: spec, afterPlacement: committed})
	return f.err
}

type fakePlans struct {
	plan string
	err  error
}

func (f fakePlans) GetTenantPlan(context.Context, string) (string, error) { return f.plan, f.err }

type fakeStore struct {
	tenant Tenant
	err    error
	got    Request
	cell   string
}

func (f *fakeStore) Provision(_ context.Context, cellID string, req Request) (Tenant, error) {
	f.got, f.cell = req, cellID
	return f.tenant, f.err
}

func serve(t *testing.T, store *fakeStore, placement *fakePlacement, body string) *httptest.ResponseRecorder {
	t.Helper()
	return serveWith(t, store, placement, &fakeTenantCRs{placement: placement}, fakePlans{plan: "starter"}, body)
}

func serveWith(t *testing.T, store *fakeStore, placement *fakePlacement, crs *fakeTenantCRs, plans fakePlans, body string) *httptest.ResponseRecorder {
	t.Helper()
	h := NewHandler(store, placement, crs, plans, func(err error) bool { return errors.Is(err, errBusy) },
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, Route, strings.NewReader(body)))
	return rec
}

const validBody = `{"tenant_id":"tn-0123456789abcdef","slug":"ana","display_name":"Ana","owner_id":"u-1","account_id":"acct-1","first_team_of_owner":true,"subscription_plan":"starter"}`

// The store gets the cell the placement picked and the request as sent; a created tenant is
// 201 and an existing one 200.
func TestHandlerWritesOnThePlacedCell(t *testing.T) {
	store := &fakeStore{tenant: Tenant{TenantID: "tn-0123456789abcdef", CellID: "cell-1", Created: true}}
	rec := serve(t, store, &fakePlacement{cell: "cell-1"}, validBody)
	if rec.Code != http.StatusCreated || store.cell != "cell-1" || !store.got.FirstTeamOfOwner || store.got.SubscriptionPlan != "starter" {
		t.Fatalf("status %d, store saw cell %q and %+v", rec.Code, store.cell, store.got)
	}

	store.tenant.Created = false
	if rec := serve(t, store, &fakePlacement{cell: "cell-1"}, validBody); rec.Code != http.StatusOK {
		t.Fatalf("existing tenant: status %d, want 200", rec.Code)
	}
}

// A request the store must never see is 400, and the placement is not asked.
func TestHandlerRefusesAnInvalidRequestBeforePlacement(t *testing.T) {
	var base map[string]any
	if err := json.Unmarshal([]byte(validBody), &base); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(map[string]any){
		"tenant id without prefix": func(b map[string]any) { b["tenant_id"] = "0123456789abcdef" },
		"upper case slug":          func(b map[string]any) { b["slug"] = "Ana" },
		"empty display name":       func(b map[string]any) { b["display_name"] = "" },
		"no owner":                 func(b map[string]any) { delete(b, "owner_id") },
		"no account":               func(b map[string]any) { delete(b, "account_id") },
		"negative limit":           func(b map[string]any) { b["account_tenant_limit"] = -1 },
		"plan with spaces":         func(b map[string]any) { b["subscription_plan"] = "pro plan" },
		"unknown field":            func(b map[string]any) { b["cell_id"] = "cell-0" },
	}
	for name, mutate := range cases {
		body := map[string]any{}
		for k, v := range base {
			body[k] = v
		}
		mutate(body)
		raw, _ := json.Marshal(body)
		placement := &fakePlacement{cell: "cell-1"}
		rec := serve(t, &fakeStore{}, placement, string(raw))
		if rec.Code != http.StatusBadRequest || placement.asked {
			t.Errorf("%s: status %d, placement asked %v; want 400 before placement", name, rec.Code, placement.asked)
		}
	}
}

// Each refusal has its own status and code, so the console can tell the user what happened.
func TestHandlerMapsRefusals(t *testing.T) {
	cases := []struct {
		name     string
		storeErr error
		placeErr error
		status   int
		code     string
	}{
		{"limit", &LimitError{Limit: 1, Current: 1}, nil, http.StatusConflict, "tenant_limit_reached"},
		{"tenant id", ErrTenantIDTaken, nil, http.StatusConflict, "tenant_id_taken"},
		{"slug", ErrSlugTaken, nil, http.StatusConflict, "slug_taken"},
		{"no cell", nil, errBusy, http.StatusServiceUnavailable, "placement_unavailable"},
		{"anything else", errors.New("disk on fire"), nil, http.StatusInternalServerError, "internal_error"},
	}
	for _, c := range cases {
		rec := serve(t, &fakeStore{err: c.storeErr}, &fakePlacement{cell: "cell-1", err: c.placeErr}, validBody)
		var answer struct {
			Code    string `json:"code"`
			Limit   int    `json:"limit"`
			Current int    `json:"current"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &answer)
		if rec.Code != c.status || answer.Code != c.code {
			t.Errorf("%s: %d %q, want %d %q", c.name, rec.Code, answer.Code, c.status, c.code)
		}
		if c.code == "tenant_limit_reached" && (answer.Limit != 1 || answer.Current != 1) {
			t.Errorf("limit answer = %+v, want limit 1 current 1", answer)
		}
	}
}

// A tenant gets its Tenant CR when it is created, on the cell the placement picked, so an
// admin can pin it before its first project: the pin patches that CR. The CR is written
// once the placement transaction committed, never inside it.
func TestHandlerCreatesTheTenantCROnThePlacedCell(t *testing.T) {
	placement := &fakePlacement{cell: "cell-1"}
	crs := &fakeTenantCRs{placement: placement}
	store := &fakeStore{tenant: Tenant{TenantID: "tn-0123456789abcdef", CellID: "cell-1", Created: true}}

	rec := serveWith(t, store, placement, crs, fakePlans{plan: "pro"}, validBody)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status %d %s, want 201", rec.Code, rec.Body)
	}
	want := ensuredTenant{tenantID: "tn-0123456789abcdef", spec: ports.TenantCRSpec{Plan: "pro", CellID: "cell-1"}, afterPlacement: true}
	if len(crs.calls) != 1 || crs.calls[0] != want {
		t.Fatalf("EnsureTenant calls = %+v, want exactly %+v", crs.calls, want)
	}
}

// The console retries a 503 with the same tenant id, which resolves to the tenant already
// written: the retry still ensures the CR, with the cell the tenant has, so a CR that failed
// the first time is created by the retry.
func TestHandlerEnsuresTheTenantCRWhenTheTenantAlreadyExists(t *testing.T) {
	placement := &fakePlacement{cell: "cell-0"}
	crs := &fakeTenantCRs{placement: placement}
	store := &fakeStore{tenant: Tenant{TenantID: "tn-0123456789abcdef", CellID: "cell-1", Created: false}}

	rec := serveWith(t, store, placement, crs, fakePlans{plan: "starter"}, validBody)

	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s, want 200", rec.Code, rec.Body)
	}
	if len(crs.calls) != 1 || crs.calls[0].spec.CellID != "cell-1" {
		t.Fatalf("EnsureTenant calls = %+v, want one on the tenant's own cell-1", crs.calls)
	}
}

// A tenant whose CR could not be written, or whose plan could not be read, is answered
// 503, which the console retries with the same request; no tenant is answered as ready.
func TestHandlerAnswers503WhenTheTenantCRIsNotWritten(t *testing.T) {
	cases := map[string]struct {
		crErr     error
		plans     fakePlans
		wantCalls int
	}{
		"the CR write fails":  {crErr: errors.New("apiserver unavailable"), plans: fakePlans{plan: "starter"}, wantCalls: 1},
		"the plan is unknown": {plans: fakePlans{plan: "platinum"}, wantCalls: 0},
		"the plan read fails": {plans: fakePlans{err: errors.New("database down")}, wantCalls: 0},
	}
	for name, c := range cases {
		placement := &fakePlacement{cell: "cell-1"}
		crs := &fakeTenantCRs{placement: placement, err: c.crErr}
		store := &fakeStore{tenant: Tenant{TenantID: "tn-0123456789abcdef", CellID: "cell-1", Created: true}}

		rec := serveWith(t, store, placement, crs, c.plans, validBody)

		var answer struct {
			Code     string `json:"code"`
			TenantID string `json:"tenant_id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &answer)
		if rec.Code != http.StatusServiceUnavailable || answer.Code != "tenant_resource_unavailable" || answer.TenantID != "" {
			t.Errorf("%s: %d %s, want 503 tenant_resource_unavailable with no tenant", name, rec.Code, rec.Body)
		}
		if len(crs.calls) != c.wantCalls {
			t.Errorf("%s: EnsureTenant called %d times, want %d", name, len(crs.calls), c.wantCalls)
		}
	}
}

// A refused tenant has no CR to write.
func TestHandlerWritesNoTenantCRForARefusedTenant(t *testing.T) {
	placement := &fakePlacement{cell: "cell-1"}
	crs := &fakeTenantCRs{placement: placement}
	rec := serveWith(t, &fakeStore{err: ErrSlugTaken}, placement, crs, fakePlans{plan: "starter"}, validBody)
	if rec.Code != http.StatusConflict || len(crs.calls) != 0 {
		t.Fatalf("status %d, EnsureTenant calls %+v; want 409 and no call", rec.Code, crs.calls)
	}
}

// No tenant id provisioning accepts is longer than naming.MaxTenantIDLength: the tenant is
// one level of every tenant repository name, whose length budget counts that maximum.
func TestNoProvisionedTenantIDExceedsTheRepositoryBudget(t *testing.T) {
	for n := naming.MaxTenantIDLength + 1; n <= naming.MaxTenantIDLength+8; n++ {
		if id := "tn-" + strings.Repeat("a", n-len("tn-")); tenantIDPattern.MatchString(id) {
			t.Errorf("a tenant id of %d characters was accepted, longer than naming.MaxTenantIDLength (%d)", n, naming.MaxTenantIDLength)
		}
	}
}
