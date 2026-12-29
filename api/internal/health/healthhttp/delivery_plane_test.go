// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package healthhttp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The health routes name the delivery plane, so an install without one (prod-host, #1912)
// reads as a mode and not as a failure: liveness, readiness and the deep check all say it,
// and an install without a delivery plane is ready and healthy with no cell.

func healthBody(t *testing.T, handler http.HandlerFunc, path string) (int, map[string]string) {
	t.Helper()
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodGet, path, nil))
	body := map[string]string{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: decode %q: %v", path, rec.Body.String(), err)
	}
	return rec.Code, body
}

type zeroCells struct{}

func (zeroCells) DiscoveredCellCount() int { return 0 }
func (zeroCells) IsDynamic() bool          { return true }

func TestHealthRoutes_NameTheDeliveryPlane(t *testing.T) {
	for _, mode := range []string{"cells", "none"} {
		h := NewHealthHandler(&fakeDBHealthChecker{}).WithDeliveryPlane(mode)
		for path, handler := range map[string]http.HandlerFunc{
			"/api/v1/health":       h.Health,
			"/api/v1/health/ready": h.Ready,
			"/api/v1/health/deep":  h.DeepHealth,
		} {
			code, body := healthBody(t, handler, path)
			if code != http.StatusOK {
				t.Errorf("%s with delivery plane %s = %d, want 200", path, mode, code)
			}
			if body["delivery_plane"] != mode {
				t.Errorf("%s: delivery_plane = %q, want %q", path, body["delivery_plane"], mode)
			}
		}
	}
}

// With no delivery plane there is no cell to discover, and zero cells is the mode, not a
// degraded API.
func TestDeepHealth_ZeroCellsIsHealthyWithoutADeliveryPlane(t *testing.T) {
	h := NewHealthHandler(&fakeDBHealthChecker{}).WithCellDiscovery(zeroCells{}).WithDeliveryPlane("none")

	code, body := healthBody(t, h.DeepHealth, "/api/v1/health/deep")

	if code != http.StatusOK || body["status"] != "ok" {
		t.Errorf("deep health = %d %v, want 200 and status ok", code, body)
	}
}

// With cells, zero discovered cells stays degraded: staging, preprod and production keep the
// signal that no deploy can run.
func TestDeepHealth_ZeroCellsIsDegradedWithCells(t *testing.T) {
	h := NewHealthHandler(&fakeDBHealthChecker{}).WithCellDiscovery(zeroCells{}).WithDeliveryPlane("cells")

	code, body := healthBody(t, h.DeepHealth, "/api/v1/health/deep")

	if code != http.StatusServiceUnavailable || body["status"] != "degraded" {
		t.Errorf("deep health = %d %v, want 503 and status degraded", code, body)
	}
}
