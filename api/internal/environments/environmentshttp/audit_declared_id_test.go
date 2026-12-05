// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environmentshttp

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/routestest"
)

// TestEnvironmentsCreateDeclaresProjectAsResourceID — B-059 FR-002.
//
// POST /api/v1/environments carried its project in the body under the
// `project` key. Declaring it keeps environment.created joinable to the
// project it was created under.
func TestEnvironmentsCreateDeclaresProjectAsResourceID(t *testing.T) {
	// Arrange.
	h := NewEnvironmentHandler(&fakeEnvMgr{})
	body := `{"name":"staging","project":"my-api"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/environments", bytes.NewBufferString(body))
	req = routestest.WithAuditSlot(routestest.WithAuth(req, routestest.DefaultUserContext()))

	// Act.
	h.Create(httptest.NewRecorder(), req)

	// Assert.
	if got := routestest.DeclaredResourceID(req); got != "my-api" {
		t.Fatalf("handler declared resource_id %q; want %q", got, "my-api")
	}
}
