// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The deletion status route is mounted outside the Auth group (#2030); its own middleware must
// still refuse a caller that brings no credentials, and a forged service header.
func TestTenantDeletionStatusRouteRefusesACallerWithNoCredentials(t *testing.T) {
	router := NewRouter(fullProtectedConfig())
	cases := map[string]map[string]string{
		"no credentials":         {},
		"a wrong service secret": {"X-Service-Auth": "not-the-secret", "X-Loop-Runtime-User-ID": "u-1", "X-Loop-Runtime-Tenant": "tn-1"},
	}
	for name, headers := range cases {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/tn-1/deletion", nil)
			for k, v := range headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("GET /api/v1/tenants/tn-1/deletion with %s answered %d %s, want 401", name, rec.Code, rec.Body.String())
			}
		})
	}
}
