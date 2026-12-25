// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"strings"
	"testing"
	"time"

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
