// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package rollbackhttp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
)

// A rollback of an environment its cell's operator delivers is refused with a 409 that says
// why, not a 500: the outbox does not carry rollbacks before slice 1 (#1658).
func TestRollback_OfAnEnvironmentTheOperatorDeliversIsAConflictThatSaysWhy(t *testing.T) {
	projects := &fakeRollbackProjectStore{project: &ports.ProjectResult{ID: "p1", Name: "my-api"}}
	svc := &fakeRollbackService{
		err: fmt.Errorf("roll back my-api/production: a rollback of an environment registered for delivery: %w", ports.ErrDeliveryOperationNotSupported),
	}
	h := NewRollbackHandler(projects, svc, "dev.getloopscale.com")

	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/my-api/rollback", bytes.NewBufferString(`{"environment":"production"}`))
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	req = routestest.WithChiParam(req, "name", "my-api")
	w := httptest.NewRecorder()

	h.Create(w, req)

	var body struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", w.Body.String(), err)
	}
	if w.Code != http.StatusConflict || body.Code != "ROLLBACK_NOT_SUPPORTED" || !strings.Contains(body.Message, "cell") {
		t.Errorf("the rollback answered %d %s, want 409 ROLLBACK_NOT_SUPPORTED naming the cell's delivery", w.Code, w.Body.String())
	}
}
