// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/getloopscale/loop-runtime/api/internal/edgeresolver"
)

func env(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestTheConfigurationDefaultsToLoopbackThirtySecondsAndOneHour(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{"EDGE_RESOLVER_KVS_ARN": "arn:aws:cloudfront::123456789012:key-value-store/routes"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.listen != "127.0.0.1:9181" || cfg.metricsListen != "127.0.0.1:9182" {
		t.Errorf("listen %q and metrics %q, want the loopback defaults", cfg.listen, cfg.metricsListen)
	}
	if cfg.interval != edgeresolver.DefaultInterval || cfg.maxAge != edgeresolver.DefaultMaxAge {
		t.Errorf("interval %s and maximum age %s, want 30s and 1h", cfg.interval, cfg.maxAge)
	}
}

func TestTheConfigurationReadsEveryVariable(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{
		"EDGE_RESOLVER_KVS_ARN":        "arn",
		"EDGE_RESOLVER_LISTEN":         "127.0.0.1:1",
		"EDGE_RESOLVER_METRICS_LISTEN": "0.0.0.0:2",
		"EDGE_RESOLVER_INTERVAL":       "2s",
		"EDGE_RESOLVER_MAX_AGE":        "10s",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.listen != "127.0.0.1:1" || cfg.metricsListen != "0.0.0.0:2" || cfg.interval != 2*time.Second || cfg.maxAge != 10*time.Second {
		t.Fatalf("configuration %+v does not hold the variables", cfg)
	}
}

func TestTheConfigurationRefusesWhatItCannotRunWith(t *testing.T) {
	for name, values := range map[string]map[string]string{
		"no store":                             {},
		"an interval that is not a duration":   {"EDGE_RESOLVER_KVS_ARN": "arn", "EDGE_RESOLVER_INTERVAL": "often"},
		"a zero interval":                      {"EDGE_RESOLVER_KVS_ARN": "arn", "EDGE_RESOLVER_INTERVAL": "0s"},
		"a maximum age not above the interval": {"EDGE_RESOLVER_KVS_ARN": "arn", "EDGE_RESOLVER_INTERVAL": "1m", "EDGE_RESOLVER_MAX_AGE": "1m"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadConfig(env(values))
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), "EDGE_RESOLVER_") {
				t.Fatalf("error %q does not name the variable", err)
			}
		})
	}
}

type routes map[string]string

func (r routes) Entries(context.Context) (map[string]string, error) { return r, nil }

// In a pod the metrics address is the one the kubelet and Prometheus reach, so it carries
// /healthz for the readiness probe. /ask stays on the loopback address alone: what a
// host maps to is Caddy's question, not the network's.
func TestTheMetricsAddressReportsHealthAndNeverAnswersForAHost(t *testing.T) {
	registry := prometheus.NewRegistry()
	resolver, err := edgeresolver.New(edgeresolver.Config{
		Store:      routes{"route:shop.customer.test": `{"cellId":"cell-1"}`},
		Registerer: registry,
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := metricsHandler(registry, resolver)
	get := func(path string) int {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code
	}
	if code := get("/healthz"); code != http.StatusServiceUnavailable {
		t.Errorf("/healthz before the first read = %d, want 503", code)
	}
	if err := resolver.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code := get("/healthz"); code != http.StatusOK {
		t.Errorf("/healthz after a good read = %d, want 200", code)
	}
	if code := get("/metrics"); code != http.StatusOK {
		t.Errorf("/metrics = %d, want 200", code)
	}
	if code := get("/ask?domain=shop.customer.test"); code != http.StatusNotFound {
		t.Errorf("/ask on the metrics address = %d, want 404: it answers on loopback only", code)
	}
}
