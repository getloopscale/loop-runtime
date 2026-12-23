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

// scaleNamed posts body as a scale of project "shop", for a Pro tenant on a cluster with KEDA
// whose releases render with progressive delivery, and reports whether the config was written.
func scaleNamed(t *testing.T, body string) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	return scaleNamedIn(t, true, body)
}

func scaleNamedIn(t *testing.T, progressive bool, body string) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	projects := &fakeScaleProjectStore{
		project: &ports.ProjectResult{ID: "p1", Name: "shop", TeamID: "tn-test-123"},
	}
	applied := false
	apply := func(_ context.Context, _ ScaleConfigInput) (bool, error) {
		applied = true
		return true, nil
	}
	h := NewScaleHandler(projects, apply, true)
	h.SetPlanTierStore(fakePlanTierStore{plan: "pro"})
	h.SetProgressiveDelivery(progressive)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/shop/scale", bytes.NewBufferString(body))
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	req = routestest.WithChiParam(req, "name", "shop")
	w := httptest.NewRecorder()
	h.Scale(w, req)
	return w, applied
}

// Scaling to zero makes a ScaledObject named "<project>-<app>-scaledobject", and KEDA
// reconciles at most 63 characters of it. In project "shop" an app of 46 characters gives 64:
// the request is refused before anything is saved, with how much to shorten. A request
// without min scales to zero too.
func TestScaleRefusesScaleToZeroWhoseScaledObjectNameKEDACannotReconcile(t *testing.T) {
	app := strings.Repeat("a", 46)
	for name, body := range map[string]string{
		"min 0":      `{"environment":"production","app":"` + app + `","min":0,"max":3}`,
		"min absent": `{"environment":"production","app":"` + app + `","max":3}`,
	} {
		t.Run(name, func(t *testing.T) {
			w, applied := scaleNamed(t, body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("want 400, got %d body=%s", w.Code, w.Body.String())
			}
			got := w.Body.String()
			for _, want := range []string{"SCALED_OBJECT_NAME_TOO_LONG", "project 'shop'", "'" + app + "'", "64 characters", "at most 63", "by 1 character,"} {
				if !strings.Contains(got, want) {
					t.Errorf("body lacks %q: %s", want, got)
				}
			}
			if applied {
				t.Error("the scaling config was written for a name KEDA cannot reconcile")
			}
		})
	}
}

// The message says the whole excess, in characters.
func TestScaleNamesTheWholeExcess(t *testing.T) {
	w, _ := scaleNamed(t, `{"environment":"production","app":"`+strings.Repeat("a", 50)+`","min":0,"max":3}`)
	if !strings.Contains(w.Body.String(), "by 5 characters,") {
		t.Fatalf("body does not ask to shorten by 5 characters: %s", w.Body.String())
	}
}

// What makes no ScaledObject is not refused: a ScaledObject name that fits, an HPA of its own
// (min 1 or more) and fixed replicas, for a name that would not fit a ScaledObject.
func TestScaleAcceptsWhatMakesNoOversizedScaledObject(t *testing.T) {
	long := strings.Repeat("a", 46)
	for name, body := range map[string]string{
		"scale to zero, 63 characters": `{"environment":"production","app":"` + strings.Repeat("a", 45) + `","min":0,"max":3}`,
		"HPA of its own":               `{"environment":"production","app":"` + long + `","min":1,"max":3}`,
		"equal bounds":                 `{"environment":"production","app":"` + long + `","min":2,"max":2}`,
		"fixed replicas":               `{"environment":"production","app":"` + long + `","replicas":2}`,
	} {
		t.Run(name, func(t *testing.T) {
			w, applied := scaleNamed(t, body)
			if w.Code != http.StatusOK {
				t.Fatalf("want 200, got %d body=%s", w.Code, w.Body.String())
			}
			if !applied {
				t.Error("the scaling config was not written")
			}
		})
	}
}

// Without progressive delivery every autoscaled app gets a ScaledObject, so an HPA range of a
// long name is refused too; fixed replicas are not.
func TestScaleWithoutProgressiveDeliveryChecksEveryAutoscaledApp(t *testing.T) {
	long := strings.Repeat("a", 46)
	w, applied := scaleNamedIn(t, false, `{"environment":"production","app":"`+long+`","min":1,"max":3}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "SCALED_OBJECT_NAME_TOO_LONG") {
		t.Fatalf("want 400 SCALED_OBJECT_NAME_TOO_LONG, got %d body=%s", w.Code, w.Body.String())
	}
	if applied {
		t.Error("the scaling config was written for a name KEDA cannot reconcile")
	}
	if w, _ := scaleNamedIn(t, false, `{"environment":"production","app":"`+long+`","replicas":2}`); w.Code != http.StatusOK {
		t.Fatalf("fixed replicas: want 200, got %d body=%s", w.Code, w.Body.String())
	}
}

// Equal bounds are stored as fixed replicas (scaling.applyScalingRow), so they make no
// ScaledObject in either mode.
func TestScaleWithoutProgressiveDeliveryAcceptsEqualBoundsForLongAppName(t *testing.T) {
	w, applied := scaleNamedIn(t, false, `{"environment":"production","app":"`+strings.Repeat("a", 46)+`","min":2,"max":2}`)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", w.Code, w.Body.String())
	}
	if !applied {
		t.Error("the scaling config was not written")
	}
}
