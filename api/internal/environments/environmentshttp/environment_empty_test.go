// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environmentshttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/routestest"
)

// emptiness answers whether the environment asked for is Empty and records what was asked.
type emptiness struct {
	empty bool
	err   error
	asked []string
}

func (e *emptiness) EnvironmentEmpty(_ context.Context, tenantID, project, environment string) (bool, error) {
	e.asked = append(e.asked, tenantID+"/"+project+"/"+environment)
	return e.empty, e.err
}

func getEnvironment(t *testing.T, h *EnvironmentHandler, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	req = routestest.WithChiParam(req, "name", "production")
	w := httptest.NewRecorder()
	h.Get(w, req)
	return w
}

func environmentStatus(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("GET answered %d, want 200: %s", w.Code, w.Body.String())
	}
	var got EnvironmentDetail
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got.Status
}

func TestAnEnvironmentWhoseLastAppWasRemovedIsEmpty(t *testing.T) {
	lookup := &emptiness{empty: true}
	h := NewEnvironmentHandler(&fakeEnvMgr{detail: &EnvironmentDetail{Name: "production", Status: "active"}}).
		WithEmptiness(lookup)

	if got := environmentStatus(t, getEnvironment(t, h, "/api/v1/environments/production?project=shop")); got != EnvironmentStatusEmpty {
		t.Errorf("status = %q, want %q", got, EnvironmentStatusEmpty)
	}
	want := routestest.DefaultUserContext().TenantID + "/shop/production"
	if len(lookup.asked) != 1 || lookup.asked[0] != want {
		t.Errorf("asked %v, want [%s]", lookup.asked, want)
	}
}

func TestAnEnvironmentThatServesAReleaseStaysActive(t *testing.T) {
	h := NewEnvironmentHandler(&fakeEnvMgr{detail: &EnvironmentDetail{Name: "production", Status: "active"}}).
		WithEmptiness(&emptiness{})

	if got := environmentStatus(t, getEnvironment(t, h, "/api/v1/environments/production")); got != "active" {
		t.Errorf("status = %q, want active", got)
	}
}

func TestAnEnvironmentWhoseEmptinessCannotBeReadIsNotAnsweredActive(t *testing.T) {
	h := NewEnvironmentHandler(&fakeEnvMgr{detail: &EnvironmentDetail{Name: "production", Status: "active"}}).
		WithEmptiness(&emptiness{err: errors.New("connection refused")})

	if w := getEnvironment(t, h, "/api/v1/environments/production"); w.Code != http.StatusInternalServerError {
		t.Errorf("GET answered %d, want 500: %s", w.Code, w.Body.String())
	}
}
