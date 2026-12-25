// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package planlimits

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

func ptr(v int64) *int64 { return &v }

type fakeStore struct {
	tenants  map[string]string // tenant -> plan ("" for no subscription)
	limits   map[string]map[string]Limit
	planErr  error
	limitErr error
	asked    string
	// overrides holds the active overrides of each tenant's account, by metric.
	overrides   map[string]map[string]int64
	overrideErr error
}

func (f *fakeStore) ListAccountLimitOverrides(_ context.Context, id string) (map[string]int64, error) {
	return f.overrides[id], f.overrideErr
}

func (f *fakeStore) TenantExists(_ context.Context, id string) (bool, error) {
	_, ok := f.tenants[id]
	return ok, nil
}

func (f *fakeStore) GetTenantPlan(_ context.Context, id string) (string, error) {
	return f.tenants[id], f.planErr
}

func (f *fakeStore) ListLimits(_ context.Context, plan string) (map[string]Limit, error) {
	f.asked = plan
	return f.limits[plan], f.limitErr
}

func get(t *testing.T, s Store, tenant string) (*httptest.ResponseRecorder, Answer) {
	t.Helper()
	r := chi.NewRouter()
	r.Get(Route, NewHandler(s, slog.New(slog.NewTextHandler(io.Discard, nil))).ServeHTTP)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/v1/tenants/"+tenant+"/plan-limits", nil))
	var answer Answer
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
			t.Fatalf("answer is not JSON: %v: %s", err, rec.Body)
		}
	}
	return rec, answer
}

var proLimits = map[string]Limit{
	"database_size_mb": {Hard: ptr(1024)},
	"builds_per_month": {Soft: ptr(5000)},
	"projects":         {Hard: ptr(3)},
}

// One answer carries the tenant's plan and every limit of it, hard and soft, with null for
// "no limit".
func TestHandlerAnswersThePlanAndEveryLimit(t *testing.T) {
	s := &fakeStore{tenants: map[string]string{"tn-1": "pro"}, limits: map[string]map[string]Limit{"pro": proLimits}}
	rec, answer := get(t, s, "tn-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if answer.TenantID != "tn-1" || answer.Plan != "pro" || len(answer.Limits) != 3 {
		t.Fatalf("answer = %+v", answer)
	}
	if got := answer.Limits["database_size_mb"]; got.Hard == nil || *got.Hard != 1024 || got.Soft != nil {
		t.Errorf("database_size_mb = %+v, want hard 1024 and no soft limit", got)
	}
	var raw map[string]map[string]map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &raw)
	if v, present := raw["limits"]["builds_per_month"]["hard_limit"]; !present || v != nil {
		t.Errorf("an unlimited hard limit must be null in the answer, got %v (present %v)", v, present)
	}
}

// A tenant with no subscription is on the starter plan, as everywhere else.
func TestHandlerAnswersStarterForATenantWithoutSubscription(t *testing.T) {
	s := &fakeStore{tenants: map[string]string{"tn-1": ""}, limits: map[string]map[string]Limit{"starter": {"database_size_mb": {Hard: ptr(512)}}}}
	rec, answer := get(t, s, "tn-1")
	if rec.Code != http.StatusOK || answer.Plan != "starter" || s.asked != "starter" {
		t.Fatalf("status %d, plan %q, limits read for %q; want 200 and starter", rec.Code, answer.Plan, s.asked)
	}
}

func TestHandlerAnswers404ForAnUnknownTenant(t *testing.T) {
	s := &fakeStore{tenants: map[string]string{}}
	rec, _ := get(t, s, "tn-missing")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", rec.Code)
	}
}

// A plan with no limit rows is a broken seed, never "no limits": the answer is an error.
func TestHandlerRefusesAPlanWithoutLimits(t *testing.T) {
	s := &fakeStore{tenants: map[string]string{"tn-1": "pro"}, limits: map[string]map[string]Limit{}}
	rec, _ := get(t, s, "tn-1")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500", rec.Code)
	}
}

// A store that cannot be read is a 500, not an answer with defaults.
func TestHandlerAnswers500WhenTheStoreFails(t *testing.T) {
	for name, s := range map[string]*fakeStore{
		"plan":   {tenants: map[string]string{"tn-1": "pro"}, planErr: errors.New("db down")},
		"limits": {tenants: map[string]string{"tn-1": "pro"}, limitErr: errors.New("db down")},
	} {
		rec, _ := get(t, s, "tn-1")
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("%s: status %d, want 500", name, rec.Code)
		}
	}
}
