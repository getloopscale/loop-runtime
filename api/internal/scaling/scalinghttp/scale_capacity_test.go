// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scalinghttp

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/placement"
)

// A scale the tenant's cell cannot reach answers 503 with Retry-After and
// CELL_CAPACITY_EXHAUSTED, says the scale was saved but not applied, and names
// the cell and the shortfall (#1027).
func TestScaleTheCellCannotReachAnswers503WithRetryAfter(t *testing.T) {
	refusal := &placement.CapacityError{
		CellID: "cell-0", Demand: placement.Demand{CPUMillis: 1800}, Reachable: placement.Demand{CPUMillis: 1100, MemoryBytes: 8 << 30},
	}
	w, _ := scaleWith(t, true, &fakeScaleDeliverer{err: fmt.Errorf("scaling: admit my-api/production on the tenant's cell: %w", refusal)})

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Retry-After"); got != "120" {
		t.Errorf("Retry-After = %q, want 120", got)
	}
	body := w.Body.String()
	for _, want := range []string{"CELL_CAPACITY_EXHAUSTED", "saved but not applied", "Cell cell-0", "short by 700m CPU"} {
		if !strings.Contains(body, want) {
			t.Errorf("body does not say %q: %s", want, body)
		}
	}
}
