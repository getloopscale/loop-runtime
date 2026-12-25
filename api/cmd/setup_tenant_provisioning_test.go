// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/tenantprovisioning"
)

const consoleSA = "system:serviceaccount:loop-runtime-system:loop-console"

// oneCell places every tenant on cell-1 and records whether it was asked.
type oneCell struct{ asked bool }

func (o *oneCell) AssignAndExecute(ctx context.Context, fn func(context.Context, string) error) error {
	o.asked = true
	return fn(ctx, "cell-1")
}

// ensuredCRs records the Tenant CRs the route ensures.
type ensuredCRs struct{ specs map[string]ports.TenantCRSpec }

func (e *ensuredCRs) EnsureTenant(_ context.Context, tenantID string, spec ports.TenantCRSpec) error {
	if e.specs == nil {
		e.specs = map[string]ports.TenantCRSpec{}
	}
	e.specs[tenantID] = spec
	return nil
}

type echoTenants struct{}

func (echoTenants) Provision(_ context.Context, cellID string, req tenantprovisioning.Request) (tenantprovisioning.Tenant, error) {
	return tenantprovisioning.Tenant{TenantID: req.TenantID, Slug: req.Slug, AccountID: req.AccountID, CellID: cellID, Role: "owner", Created: true}, nil
}

func TestTenantProvisioningRouteIsOffWithoutProvisioners(t *testing.T) {
	if h := tenantProvisioningRoute(config.Config{}, echoTenants{}, &oneCell{}, &ensuredCRs{}, nil, reviewAs(consoleSA), slog.New(slog.NewTextHandler(io.Discard, nil))); h != nil {
		t.Fatal("the route is built with nobody allowed to call it")
	}
}

// Built, the route creates a tenant only for the console's service account: no token is 401,
// another workload is 403, and neither reaches the placement engine.
func TestTenantProvisioningRouteCreatesOnlyForTheConsole(t *testing.T) {
	cfg := config.Config{TenantProvisioners: []string{consoleSA}}
	body := `{"tenant_id":"tn-0123456789abcdef","slug":"ana","display_name":"ana","owner_id":"u-1","account_id":"acct-1"}`
	crs := &ensuredCRs{}
	serve := func(caller, header string) (*httptest.ResponseRecorder, *oneCell) {
		engine := &oneCell{}
		h := tenantProvisioningRoute(cfg, echoTenants{}, engine, crs, nil, reviewAs(caller), slog.New(slog.NewTextHandler(io.Discard, nil)))
		router := chi.NewRouter()
		router.Post(tenantprovisioning.Route, h.ServeHTTP)
		req := httptest.NewRequest(http.MethodPost, tenantprovisioning.Route, strings.NewReader(body))
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec, engine
	}

	if rec, engine := serve(consoleSA, ""); rec.Code != http.StatusUnauthorized || engine.asked {
		t.Errorf("no token: status %d, placement asked %v; want 401 and no placement", rec.Code, engine.asked)
	}
	if rec, engine := serve(loopdatabasesSA, "Bearer token"); rec.Code != http.StatusForbidden || engine.asked {
		t.Errorf("another workload: status %d, placement asked %v; want 403 and no placement", rec.Code, engine.asked)
	}
	rec, engine := serve(consoleSA, "Bearer token")
	if rec.Code != http.StatusCreated || !engine.asked || !strings.Contains(rec.Body.String(), `"cell_id":"cell-1"`) {
		t.Errorf("the console: status %d %s; want 201 on the placed cell", rec.Code, rec.Body)
	}
	if got := crs.specs["tn-0123456789abcdef"]; got.CellID != "cell-1" || len(crs.specs) != 1 {
		t.Errorf("Tenant CRs ensured = %+v, want only the console's tenant, on cell-1", crs.specs)
	}
}
