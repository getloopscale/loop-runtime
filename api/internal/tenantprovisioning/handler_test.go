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

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

var errBusy = errors.New("placement busy")

type fakePlacement struct {
	cell  string
	err   error
	asked bool
}

func (f *fakePlacement) AssignAndExecute(ctx context.Context, fn func(context.Context, string) error) error {
	f.asked = true
	if f.err != nil {
		return f.err
	}
	return fn(ctx, f.cell)
}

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
	h := NewHandler(store, placement, func(err error) bool { return errors.Is(err, errBusy) },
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

// No tenant id provisioning accepts is longer than naming.MaxTenantIDLength: the tenant is
// one level of every tenant repository name, whose length budget counts that maximum.
func TestNoProvisionedTenantIDExceedsTheRepositoryBudget(t *testing.T) {
	for n := naming.MaxTenantIDLength + 1; n <= naming.MaxTenantIDLength+8; n++ {
		if id := "tn-" + strings.Repeat("a", n-len("tn-")); tenantIDPattern.MatchString(id) {
			t.Errorf("a tenant id of %d characters was accepted, longer than naming.MaxTenantIDLength (%d)", n, naming.MaxTenantIDLength)
		}
	}
}
