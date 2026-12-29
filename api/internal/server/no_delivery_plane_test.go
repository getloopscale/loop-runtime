// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package server

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/middleware/ratelimit"
	"github.com/getloopscale/loop-runtime/api/internal/surfaces"
	errorshttp "github.com/getloopscale/loop-runtime/pkg/errors/http"
)

// An install without a delivery plane (LOOP_RUNTIME_DELIVERY_PLANE=none, #1912) answers every
// route that needs a cell with 409 NO_DELIVERY_PLANE, and serves the rest as any install does.
// An install with cells, which every environment but prod-host is, keeps its routes as they were.

// noDeliveryPlaneConfig is the full fixture of an install without a delivery plane, with a
// working rate limiter: its mutations keep the limit every mutation has.
func noDeliveryPlaneConfig() Config {
	cfg := fullProtectedConfig()
	cfg.DeliveryPlane = config.DeliveryPlaneNone
	cfg.Guards.RateLimiter = ratelimit.NewRateLimiter(1000, time.Hour)
	cfg.Logger = slog.New(slog.DiscardHandler)
	return cfg
}

func noDeliveryPlaneRequest(route deliveryRoute) *http.Request {
	req := httptest.NewRequest(route.method, concretePath(route.pattern), strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer fixed")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "11111111-1111-4111-8111-111111111111")
	return req
}

// The route list is the families' own: every route a delivery family mounts with all its
// dependencies is in deliveryRoutes, and deliveryRoutes holds nothing else.
func TestNoDeliveryPlane_ListsExactlyTheRoutesAndSurfacesOfTheDeliveryFamilies(t *testing.T) {
	cfg := fullProtectedConfig()
	cfg.Surfaces = surfaces.NewRegistry()
	r := chi.NewRouter()
	ch := newRouteChains(cfg)
	for _, register := range deliveryRouteFamilies {
		register(r, cfg, ch)
	}
	recorded := map[string]bool{}
	for _, s := range cfg.Surfaces.All() {
		recorded[s.Name] = true
	}
	for _, name := range deliverySurfaces {
		if !recorded[name] {
			t.Errorf("surface %s is in deliverySurfaces but no delivery family records it", name)
		}
		delete(recorded, name)
	}
	for name := range recorded {
		t.Errorf("surface %s is recorded by a delivery family but missing from deliverySurfaces", name)
	}
	mounted := routeSet(t, r)
	listed := map[string]bool{}
	for _, route := range deliveryRoutes {
		listed[route.method+" "+route.pattern] = true
	}
	for _, rt := range sortedKeys(mounted) {
		if !listed[rt] {
			t.Errorf("%s is mounted by a delivery family but missing from deliveryRoutes: an install without a delivery plane would answer it 404", rt)
		}
	}
	for _, rt := range sortedKeys(listed) {
		if !mounted[rt] {
			t.Errorf("%s is in deliveryRoutes but no delivery family mounts it", rt)
		}
	}
}

func TestNoDeliveryPlane_EveryDeliveryRouteAnswers409WithItsCode(t *testing.T) {
	cfg := noDeliveryPlaneConfig()
	router := NewRouter(cfg)

	for _, route := range deliveryRoutes {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, noDeliveryPlaneRequest(route))

		if rec.Code != http.StatusConflict {
			t.Errorf("%s %s = %d, want 409", route.method, route.pattern, rec.Code)
			continue
		}
		var body struct {
			Code   string `json:"code"`
			Detail string `json:"detail"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s %s: decode %q: %v", route.method, route.pattern, rec.Body.String(), err)
		}
		if body.Code != NoDeliveryPlaneCode {
			t.Errorf("%s %s: code = %q, want %s", route.method, route.pattern, body.Code, NoDeliveryPlaneCode)
		}
		if !strings.Contains(body.Detail, "LOOP_RUNTIME_DELIVERY_PLANE=none") {
			t.Errorf("%s %s: detail = %q, want it to name LOOP_RUNTIME_DELIVERY_PLANE=none", route.method, route.pattern, body.Detail)
		}
	}
}

// The refusal comes after authentication, as every protected route's answer does.
func TestNoDeliveryPlane_AnUnauthenticatedCallerGets401(t *testing.T) {
	cfg := noDeliveryPlaneConfig()
	router := NewRouter(cfg)

	req := noDeliveryPlaneRequest(deliveryRoute{http.MethodGet, "/api/v1/environments"})
	req.Header.Del("Authorization")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("GET /api/v1/environments without a token = %d, want 401", rec.Code)
	}
}

func TestNoDeliveryPlane_TheRoutesThatNeedNoCellStayMounted(t *testing.T) {
	withCells := routeSet(t, NewRouter(fullProtectedConfig()))
	cfg := noDeliveryPlaneConfig()
	without := routeSet(t, NewRouter(cfg))

	for _, rt := range []string{
		"GET /api/v1/teams/members",
		"GET /api/v1/billing", "DELETE /api/v1/tenants/{id}", "GET /api/v1/auth/whoami",
	} {
		if !withCells[rt] {
			t.Fatalf("%s is not mounted with cells either: the fixture changed", rt)
		}
		if !without[rt] {
			t.Errorf("%s is not mounted without a delivery plane, want it served as with cells", rt)
		}
	}
	if len(without) != len(withCells) {
		t.Errorf("an install without a delivery plane mounts %d routes, with cells %d: want the same routes", len(without), len(withCells))
	}
}

func TestNoDeliveryPlane_TheDeliverySurfacesAreRecordedOffWithTheReason(t *testing.T) {
	cfg := noDeliveryPlaneConfig()
	cfg.Surfaces = surfaces.NewRegistry()
	NewRouter(cfg)

	off := map[string]string{}
	for _, s := range cfg.Surfaces.Disabled() {
		off[s.Name] = s.Reason
	}
	for _, name := range deliverySurfaces {
		reason, ok := off[name]
		if !ok {
			t.Errorf("surface %s is not recorded off", name)
			continue
		}
		if !strings.Contains(reason, "LOOP_RUNTIME_DELIVERY_PLANE=none") {
			t.Errorf("surface %s: reason = %q, want it to name LOOP_RUNTIME_DELIVERY_PLANE=none", name, reason)
		}
	}
}

// With cells, no route answers the refusal: staging, preprod and production keep their
// handlers.
func TestCellsInstall_NoRouteAnswersNoDeliveryPlane(t *testing.T) {
	router := NewRouter(fullProtectedConfig())

	for _, route := range deliveryRoutes {
		rec := serveRecovering(router, noDeliveryPlaneRequest(route))
		if strings.Contains(rec.Body.String(), NoDeliveryPlaneCode) {
			t.Errorf("%s %s answered %s in an install with cells", route.method, route.pattern, NoDeliveryPlaneCode)
		}
	}
}

func TestNoDeliveryPlaneCode_IsAConflict(t *testing.T) {
	if got := errorshttp.Status(ErrNoDeliveryPlane); got != http.StatusConflict {
		t.Errorf("status of %s = %d, want 409", NoDeliveryPlaneCode, got)
	}
}

func TestHealth_TheRouterReportsItsDeliveryPlane(t *testing.T) {
	for want, cfg := range map[string]Config{"cells": fullProtectedConfig(), "none": noDeliveryPlaneConfig()} {
		rec := httptest.NewRecorder()
		NewRouter(cfg).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))

		var body map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode %q: %v", rec.Body.String(), err)
		}
		if body["delivery_plane"] != want {
			t.Errorf("GET /api/v1/health: delivery_plane = %q, want %q", body["delivery_plane"], want)
		}
	}
}
