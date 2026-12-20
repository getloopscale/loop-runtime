// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package bootstraphttp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/bootstrap/bootstraphttp"
	"github.com/getloopscale/loop-runtime/api/internal/bootstrap/bootstraphttp/bootstraptest"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
)

// fullCells refuses every new tenant: no eligible cell reaches its entry
// footprint.
type fullCells struct{}

func (fullCells) AssignCell(context.Context) (string, error) { return "", fullCellsRefusal() }
func (fullCells) AssignAndExecute(context.Context, func(context.Context, string) error) error {
	return fmt.Errorf("bootstrap tx: %w", fullCellsRefusal())
}

func fullCellsRefusal() *placement.CapacityError {
	return &placement.CapacityError{CellID: "cell-0", Demand: placement.Demand{CPUMillis: 200, MemoryBytes: 256 << 20}, Reachable: placement.Demand{CPUMillis: 150, MemoryBytes: 8 << 30}}
}

// A signup no cell can take is refused with 503, Retry-After and
// CELL_CAPACITY_EXHAUSTED, not a 500 (#1027).
func TestBootstrapNoCellCanReachAnswers503WithRetryAfter(t *testing.T) {
	handler := bootstraphttp.NewBootstrapHandler(bootstraptest.NewInMemoryStore(), "", fullCells{})
	b, _ := json.Marshal(map[string]string{"admin_github_id": "1", "admin_login": "ana", "tenant_slug": "acme"})
	req := httptest.NewRequest(http.MethodPost, "/internal/bootstrap", bytes.NewReader(b))
	rec := httptest.NewRecorder()

	handler.Bootstrap(rec, req)

	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "120" {
		t.Fatalf("got %d Retry-After %q, want 503 with 120: %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "CELL_CAPACITY_EXHAUSTED") || !strings.Contains(rec.Body.String(), "short by 50m CPU") {
		t.Fatalf("body = %s, want CELL_CAPACITY_EXHAUSTED with the shortfall", rec.Body.String())
	}
}
