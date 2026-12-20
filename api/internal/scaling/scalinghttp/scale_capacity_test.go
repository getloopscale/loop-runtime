// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scalinghttp

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/placement"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	"github.com/getloopscale/loop-runtime/api/internal/scaling"
)

// cellWithoutRoom is the scaler of a cell that cannot reach the replicas a
// scale adds: 1800m more against 1100m reachable on cell-0, the preprod
// capacity run's numbers (#1027). It refuses at admission and at delivery.
type cellWithoutRoom struct{ delivered int }

func cellWithoutRoomRefusal() *placement.CapacityError {
	return &placement.CapacityError{
		CellID: "cell-0", Demand: placement.Demand{CPUMillis: 1800}, Reachable: placement.Demand{CPUMillis: 1100, MemoryBytes: 8 << 30},
	}
}

func (c *cellWithoutRoom) AdmitScale(context.Context, scaling.ScaleProposal) error {
	return cellWithoutRoomRefusal()
}

func (c *cellWithoutRoom) Deliver(context.Context, string, string, string) (scaling.Delivery, error) {
	c.delivered++
	return scaling.DeliveryNone, cellWithoutRoomRefusal()
}

// A scale its cell cannot reach changes nothing: the stored replicas stay the
// previous ones, nothing is delivered, and the answer is 503 with Retry-After
// and CELL_CAPACITY_EXHAUSTED naming the cell and the shortfall (#1027).
func TestScaleTheCellCannotReachKeepsThePreviousConfig(t *testing.T) {
	stored := map[string]int32{"api": 2}
	apply := func(_ context.Context, in ScaleConfigInput) (bool, error) {
		stored[in.AppName] = in.MaxReplicas
		return true, nil
	}
	h := NewScaleHandler(&fakeScaleProjectStore{project: &ports.ProjectResult{ID: "p1", Name: "my-api", TeamID: "tn-test-123"}}, apply, true)
	scaler := &cellWithoutRoom{}
	h.SetDeliverer(scaler)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/my-api/scale",
		bytes.NewBufferString(`{"environment":"production","app":"api","replicas":3}`))
	req = routestest.WithChiParam(routestest.WithAuth(req, routestest.DefaultUserContext()), "name", "my-api")
	w := httptest.NewRecorder()

	h.Scale(w, req)

	if stored["api"] != 2 {
		t.Errorf("stored replicas = %d; a refused scale must keep the previous 2", stored["api"])
	}
	if scaler.delivered != 0 {
		t.Errorf("delivered %d times; a refused scale delivers nothing", scaler.delivered)
	}
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Retry-After"); got != "120" {
		t.Errorf("Retry-After = %q, want 120", got)
	}
	body := w.Body.String()
	for _, want := range []string{"CELL_CAPACITY_EXHAUSTED", "was not saved", "Cell cell-0", "short by 700m CPU"} {
		if !strings.Contains(body, want) {
			t.Errorf("body does not say %q: %s", want, body)
		}
	}
}
