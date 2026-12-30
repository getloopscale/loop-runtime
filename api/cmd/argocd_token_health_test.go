// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/health/healthhttp"
)

// waitingToken is a token provider on the empty Secret pre-core writes: no token until the
// argocd-token seed fills it.
type waitingToken struct{ seeded bool }

func (w *waitingToken) Token() (string, error) {
	if !w.seeded {
		return "", errors.New("no token yet")
	}
	return "seeded", nil
}
func (w *waitingToken) Refresh() error { return nil }
func (w *waitingToken) Name() string   { return "argocd-token" }
func (w *waitingToken) Check(context.Context) error {
	if !w.seeded {
		return errors.New("argocd token Secret present but empty, waiting for the argocd-token seed")
	}
	return nil
}

type pingOK struct{}

func (pingOK) Ping() error { return nil }

// Until the seed writes the token, deploys are refused and the readiness probe still answers
// 200: readiness holds only the process and its database (#1016), and the core sync waits for
// it before the seed can run (#1402). Once the token is there, deploys go through, with no
// restart.
func TestDeployRoutesWaitForTheArgoCDTokenAndReadinessDoesNot(t *testing.T) {
	token := &waitingToken{}
	services := setupHealthServices(config.Config{}, &WorkflowDeps{ArgoCDToken: token}, nil)
	monitor := healthhttp.NewDependencyMonitor(services...)
	deploy := healthhttp.RequireDeployDependencies(monitor)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	ready := http.HandlerFunc(healthhttp.NewHealthHandler(pingOK{}, services...).Ready)

	call := func(h http.Handler) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/deploy", nil))
		return rec.Code
	}

	// The monitor marks a dependency down after DependencyDownAfter failed checks (#1260).
	for range healthhttp.DependencyDownAfter {
		monitor.RunOnce(context.Background())
	}
	if code := call(deploy); code != http.StatusServiceUnavailable {
		t.Errorf("deploy on the empty token Secret = %d, want 503", code)
	}
	if code := call(ready); code != http.StatusOK {
		t.Errorf("readiness on the empty token Secret = %d, want 200", code)
	}

	token.seeded = true
	monitor.RunOnce(context.Background())
	if code := call(deploy); code != http.StatusAccepted {
		t.Errorf("deploy once the seed wrote the token = %d, want 202", code)
	}
}
