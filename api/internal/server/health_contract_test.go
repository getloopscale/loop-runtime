// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/health/healthhttp"
)

// The ecosystem-canonical readiness name (B-123, contract rule D5).
//
// # What was here
//
// `GET /api/v1/health` for liveness and `GET /api/v1/health/deep` for readiness. The behaviour is
// right — `deep` checks the database and every registered service, answering 503 when any is
// degraded — but the NAME says how the check is implemented rather than what it answers. A
// consumer reading the surface has no way to know that "deep" is the question an orchestrator
// asks before sending traffic.
//
// Measured across nine services for the HTTP surface contract (B-115): nine different combinations
// of health paths, and this repo has the most of any of them. `/api/v1/health/ready` is the
// spelling the rest of the ecosystem is converging on.
//
// # Why adding rather than renaming
//
// `/api/v1/health/deep` has callers — the maintenance middleware special-cases the health prefix,
// and deployment probes point at it. Renaming takes the service out of rotation the moment this
// deploys. Additive by contract: both answer the same handler, and removal is its own item after a
// deprecation deadline.
//
// # Why it shares the handler rather than getting its own
//
// A second implementation of "check the database and every registered service" would drift, and
// the half that would drift silently is the degraded-detection — the part that keeps traffic off a
// node that cannot serve.

// The router is built the same way `fleet_version_route_test.go` builds it: from the REAL
// `NewRouter`, not from an isolated handler. A handler test would pass identically with the route
// never mounted — "implemented but not wired" is the defect this package already learned to guard
// against, and a health route that exists and is unreachable is the same defect with worse
// consequences.
func TestHealthContract_CanonicalReadinessIsServed(t *testing.T) {
	r := NewRouter(Config{})

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/health/ready", nil))

	if rec.Code == http.StatusNotFound {
		t.Fatalf("GET /api/v1/health/ready = 404; it is the contract's readiness name and was not served")
	}
}

// Readiness is the database alone; the deep check keeps every dependency for operators. On
// preprod, Argo CD refusing the API's token made /ready answer 503 on all five replicas and
// took the whole API out of its Service, though only deploys need Argo CD (#1016).
func TestHealthContract_ReadinessIgnoresTheDeployPathDependencies(t *testing.T) {
	r := NewRouter(Config{
		DB:             pingOK{},
		HealthServices: []healthhttp.ServiceHealthChecker{refusingArgoCD{}},
	})

	ready := httptest.NewRecorder()
	r.ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "/api/v1/health/ready", nil))
	deep := httptest.NewRecorder()
	r.ServeHTTP(deep, httptest.NewRequest(http.MethodGet, "/api/v1/health/deep", nil))

	if ready.Code != http.StatusOK {
		t.Errorf("ready = %d %s with Argo CD refusing the token, want 200", ready.Code, ready.Body.String())
	}
	if deep.Code != http.StatusServiceUnavailable || !strings.Contains(deep.Body.String(), `"argocd":"auth_failed"`) {
		t.Errorf("deep = %d %s, want 503 naming argocd auth_failed", deep.Code, deep.Body.String())
	}
}

type pingOK struct{}

func (pingOK) Ping() error { return nil }

type refusingArgoCD struct{}

func (refusingArgoCD) Name() string { return "argocd" }
func (refusingArgoCD) Check(context.Context) error {
	return fmt.Errorf("argocd: %w", healthhttp.ErrServiceAuthFailed)
}

func TestHealthContract_LivenessStaysCheap(t *testing.T) {
	// Liveness must not inherit the dependency checks. A database blip failing liveness gets a
	// recoverable process restarted, which loses in-flight work and does not fix the database.
	r := NewRouter(Config{})

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/health = %d, want 200 unconditionally", rec.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("liveness body is not JSON: %v", err)
	}
	if body["status"] != "ok" {
		t.Errorf("liveness status = %q, want ok", body["status"])
	}
}

func TestHealthContract_TheDeepNameStillAnswers(t *testing.T) {
	// It has callers: deployment probes point at it, and the maintenance middleware special-cases
	// the health prefix. Additive migration — nothing that probes today changes.
	r := NewRouter(Config{})

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/health/deep", nil))

	if rec.Code == http.StatusNotFound {
		t.Fatal("GET /api/v1/health/deep = 404; removing it breaks every probe pointing at it today")
	}
}
