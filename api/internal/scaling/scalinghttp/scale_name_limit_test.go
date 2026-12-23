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

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
)

// scaleNamed posts body as a scale of project "shop" and reports whether the
// config was written.
func scaleNamed(t *testing.T, body string) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	projects := &fakeScaleProjectStore{
		project: &ports.ProjectResult{ID: "p1", Name: "shop", TeamID: "tn-test-123"},
	}
	applied := false
	apply := func(_ context.Context, _ ScaleConfigInput) (bool, error) {
		applied = true
		return true, nil
	}
	h := NewScaleHandler(projects, apply, false)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/shop/scale", bytes.NewBufferString(body))
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	req = routestest.WithChiParam(req, "name", "shop")
	w := httptest.NewRecorder()
	h.Scale(w, req)
	return w, applied
}

// Autoscaling makes a ScaledObject named "<project>-<app>-scaledobject", and
// KEDA reconciles at most 63 characters of it. In project "shop" an app of 46
// characters gives 64: the request is refused before anything is saved, with
// how much to shorten.
func TestScaleRefusesAutoscalingWhoseScaledObjectNameKEDACannotReconcile(t *testing.T) {
	app := strings.Repeat("a", 46)
	w, applied := scaleNamed(t, `{"environment":"production","app":"`+app+`","min":1,"max":3}`)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{"SCALED_OBJECT_NAME_TOO_LONG", "64 characters", "at most 63", "by 1 character,"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q: %s", want, body)
		}
	}
	if applied {
		t.Error("the scaling config was written for a name KEDA cannot reconcile")
	}
}

func TestScaleAcceptsAutoscalingWhoseScaledObjectNameFits(t *testing.T) {
	app := strings.Repeat("a", 45)
	w, applied := scaleNamed(t, `{"environment":"production","app":"`+app+`","min":1,"max":3}`)

	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", w.Code, w.Body.String())
	}
	if !applied {
		t.Error("the scaling config was not written")
	}
}

// Fixed replicas make no ScaledObject, so the limit does not apply.
func TestScaleAcceptsFixedReplicasOfALongAppName(t *testing.T) {
	app := strings.Repeat("a", 46)
	w, applied := scaleNamed(t, `{"environment":"production","app":"`+app+`","replicas":2}`)

	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", w.Code, w.Body.String())
	}
	if !applied {
		t.Error("the scaling config was not written")
	}
}
