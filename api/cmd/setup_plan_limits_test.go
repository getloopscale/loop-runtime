// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/planlimits"
	"github.com/getloopscale/loop-runtime/api/internal/workloadauth"
)

type onePlan struct{}

func (onePlan) TenantExists(context.Context, string) (bool, error)    { return true, nil }
func (onePlan) GetTenantPlan(context.Context, string) (string, error) { return "pro", nil }
func (onePlan) ListLimits(context.Context, string) (map[string]planlimits.Limit, error) {
	size := int64(1024)
	return map[string]planlimits.Limit{"database_size_mb": {Hard: &size}}, nil
}
func (onePlan) ListAccountLimitOverrides(context.Context, string) (map[string]int64, error) {
	return nil, nil
}

type reviewAs string

func (r reviewAs) Review(context.Context, string, string) (workloadauth.Identity, error) {
	return workloadauth.Identity{Username: string(r)}, nil
}

const loopdatabasesSA = "system:serviceaccount:loop-runtime-data-plane:loopdatabases"

func TestPlanLimitsRouteIsOffWithoutReaders(t *testing.T) {
	if h := planLimitsRoute(config.Config{}, onePlan{}, reviewAs(loopdatabasesSA), slog.New(slog.NewTextHandler(io.Discard, nil))); h != nil {
		t.Fatal("the route is built with nobody allowed to read it")
	}
}

// Built, the handler answers only behind the authenticator: no token is 401, a reader's
// token is the tenant's limits.
func TestPlanLimitsRouteAnswersOnlyAnAuthenticatedReader(t *testing.T) {
	cfg := config.Config{PlanLimitsReaders: []string{loopdatabasesSA}}
	h := planLimitsRoute(cfg, onePlan{}, reviewAs(loopdatabasesSA), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if h == nil {
		t.Fatal("no handler with a reader configured")
	}
	// Mounted as router.go mounts it.
	router := chi.NewRouter()
	router.Get(planlimits.Route, h.ServeHTTP)
	path := "/internal/v1/tenants/tn-1/plan-limits"

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("no token: status %d, want 401", rec.Code)
	}

	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer projected")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("reader's token: status %d, want 200: %s", rec.Code, rec.Body)
	}
}
