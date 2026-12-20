// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package logshttp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

func debugRequest() *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/builds/bld-abc123/logs?mode=debug", nil)
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	return routestest.WithChiParam(req, "id", "bld-abc123")
}

func debugHandler() (*LogsHandler, *fakeLogQuerier) {
	querier := &fakeLogQuerier{}
	builds := &fakeLogBuildStore{build: &LogBuild{ID: "bld-abc123", TenantID: "tn-test-123", Status: "SUCCEEDED"}}
	return NewLogsHandler(builds, querier), querier
}

// The user route refuses debug mode to everyone, operators included: the unfiltered output
// is served only by the admin route, which the public edge refuses (#1014).
func TestLogs_TheUserRouteRefusesDebugMode(t *testing.T) {
	h, querier := debugHandler()
	w := httptest.NewRecorder()

	h.Get(w, debugRequest())

	if w.Code != http.StatusForbidden || querier.lastOpts.Debug {
		t.Fatalf("want 403 and no debug query, got %d debug=%v", w.Code, querier.lastOpts.Debug)
	}
}

// scopedBuilds records the tenant scope the lookup ran under: the admin route has no user
// context, and the request pool's row security answers only within a tenant's scope.
type scopedBuilds struct {
	build       *LogBuild
	scope, asks string
}

func (s *scopedBuilds) GetByID(context.Context, string) (*LogBuild, error) {
	panic("the admin route must not look a build up across tenants")
}

func (s *scopedBuilds) GetByIDForTenant(ctx context.Context, tenantID, _ string) (*LogBuild, error) {
	s.scope, _ = dbtx.TenantScope(ctx)
	s.asks = tenantID
	if s.build == nil || s.build.TenantID != tenantID {
		return nil, loopruntimeerrors.ErrBuildNotFound
	}
	return s.build, nil
}

func adminLogsRequest(tenant, build string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/tenants/"+tenant+"/builds/"+build+"/logs?tail=50", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("tenant", tenant)
	rctx.URLParams.Add("id", build)
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

func TestAdminLogs_QueriesUnfilteredWithinTheTenantScope(t *testing.T) {
	builds := &scopedBuilds{build: &LogBuild{ID: "bld-1", TenantID: "tn-x", Status: "FAILED"}}
	querier := &fakeLogQuerier{}
	w := httptest.NewRecorder()

	NewLogsHandler(builds, querier).AdminGet(true)(w, adminLogsRequest("tn-x", "bld-1"))

	if w.Code != http.StatusOK || !querier.lastOpts.Debug || querier.lastOpts.Limit != 50 {
		t.Fatalf("want 200 with a debug query of 50 lines, got %d %+v", w.Code, querier.lastOpts)
	}
	if builds.scope != "tn-x" || builds.asks != "tn-x" {
		t.Errorf("lookup ran with scope %q for tenant %q, want tn-x for both", builds.scope, builds.asks)
	}
}

func TestAdminLogs_AnswersNotFoundForABuildOfAnotherTenant(t *testing.T) {
	builds := &scopedBuilds{build: &LogBuild{ID: "bld-1", TenantID: "tn-x"}}
	w := httptest.NewRecorder()

	NewLogsHandler(builds, &fakeLogQuerier{}).AdminGet(true)(w, adminLogsRequest("tn-y", "bld-1"))

	if w.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d %s", w.Code, w.Body.String())
	}
}

func TestAdminLogs_IsNotAvailableWithoutTheAdminAPI(t *testing.T) {
	builds := &scopedBuilds{build: &LogBuild{ID: "bld-1", TenantID: "tn-x"}}
	w := httptest.NewRecorder()

	NewLogsHandler(builds, &fakeLogQuerier{}).AdminGet(false)(w, adminLogsRequest("tn-x", "bld-1"))

	if w.Code != http.StatusNotFound || builds.asks != "" {
		t.Fatalf("want 404 before any lookup, got %d (asked for %q)", w.Code, builds.asks)
	}
}
