// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// The scale endpoint answers 503 when the app's Argo CD Application is still syncing an
// earlier change ("the scale was saved but could not be applied to the running app; send
// the request again"). ScaleApplied sends it again until it is applied.
func TestScaleApplied_SendsAgainWhileTheAPIAsksForIt(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"code":"PLATFORM_DEGRADED"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer api.Close()
	engine := &Engine{base: api.URL, client: api.Client()}

	err := engine.ScaleApplied(context.Background(), "p", "production", "app", 2, time.Second, time.Millisecond)

	if err != nil {
		t.Fatalf("ScaleApplied: %v", err)
	}
	if got := calls.Load(); got != 3 {
		t.Errorf("sent %d requests, want 3", got)
	}
}

func TestScaleApplied_StopsOnARefusal(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer api.Close()
	engine := &Engine{base: api.URL, client: api.Client()}

	if err := engine.ScaleApplied(context.Background(), "p", "production", "app", 2, time.Second, time.Millisecond); err == nil {
		t.Fatal("ScaleApplied returned no error for a 400")
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("sent %d requests after a 400, want 1", got)
	}
}

func TestScaleApplied_GivesUpAfterItsTimeout(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer api.Close()
	engine := &Engine{base: api.URL, client: api.Client()}

	if err := engine.ScaleApplied(context.Background(), "p", "production", "app", 2, 20*time.Millisecond, time.Millisecond); err == nil {
		t.Fatal("ScaleApplied returned no error while the API kept answering 503")
	}
}
