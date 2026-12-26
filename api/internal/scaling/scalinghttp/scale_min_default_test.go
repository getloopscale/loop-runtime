// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scalinghttp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
)

// scaleRequestApplying posts body to a handler on a cluster without KEDA, for a tenant on
// the given plan, and returns the answer with the config the handler stored.
func scaleRequestApplying(t *testing.T, plan, body string) (*httptest.ResponseRecorder, *ScaleConfigInput) {
	t.Helper()
	projects := &fakeScaleProjectStore{
		project: &ports.ProjectResult{ID: "p1", Name: "my-api", TeamID: "tn-test-123"},
	}
	var stored *ScaleConfigInput
	apply := func(_ context.Context, cfg ScaleConfigInput) (bool, error) {
		stored = &cfg
		return true, nil
	}
	h := scaleHandlerWithPlan(projects, apply, false, plan)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/my-api/scale", bytes.NewBufferString(body))
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	req = routestest.WithChiParam(req, "name", "my-api")
	w := httptest.NewRecorder()
	h.Scale(w, req)
	return w, stored
}

// A scale request that leaves min out keeps one replica: scale to zero is only ever asked
// for with an explicit min of 0 (#1240). Before, a request without min was stored as scale
// to zero, past the plan's and the cluster's scale to zero checks, which look at min alone.
func TestScaleRequestWithoutMinKeepsOneReplica(t *testing.T) {
	w, stored := scaleRequestApplying(t, "starter", `{"environment":"production","app":"api","max":3}`)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200 (saved), got %d body=%s", w.Code, w.Body.String())
	}
	var resp scaleResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Autoscaling == nil || resp.Autoscaling.Min != 1 || resp.Autoscaling.Max != 3 {
		t.Fatalf("answered autoscaling %+v, want min 1 and max 3", resp.Autoscaling)
	}
	if resp.Autoscaling.Cooldown != nil {
		t.Errorf("answered a scale to zero cooldown of %d for an app that keeps a replica", *resp.Autoscaling.Cooldown)
	}
	if stored == nil {
		t.Fatal("the handler stored no config")
	}
	if stored.MinReplicas != 1 || stored.MaxReplicas != 3 || stored.ScaleToZero {
		t.Errorf("stored min %d, max %d, scale to zero %t; want 1, 3, false", stored.MinReplicas, stored.MaxReplicas, stored.ScaleToZero)
	}
}

// An explicit min of 0 is still scale to zero, and still meets its checks: a cluster
// without KEDA refuses it.
func TestScaleRequestWithMinZeroStillAsksForScaleToZero(t *testing.T) {
	w, stored := scaleRequestApplying(t, "pro", `{"environment":"production","app":"api","min":0,"max":3}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400 on a cluster without KEDA, got %d body=%s", w.Code, w.Body.String())
	}
	if stored != nil {
		t.Errorf("stored %+v for a refused request", *stored)
	}
}
