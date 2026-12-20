// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
)

func TestRateLimitCountersStayPerReplicaWithoutAStore(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_RATE_LIMIT_STORE_ADDR", "")
	counters, err := setupRateLimitCounters(quietLogger())
	if err != nil || counters != nil {
		t.Fatalf("got counters=%v err=%v, want nil and nil (the limiters fall back to process memory)", counters != nil, err)
	}
}

func TestRateLimitCountersShareTheConfiguredStore(t *testing.T) {
	srv := miniredis.RunT(t)
	t.Setenv("LOOP_RUNTIME_RATE_LIMIT_STORE_ADDR", srv.Addr())
	t.Setenv("LOOP_RUNTIME_RATE_LIMIT_STORE_TLS", "false")

	counters, err := setupRateLimitCounters(quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	a := counters("identity-write", 1, time.Minute, nil)
	b := counters("identity-write", 1, time.Minute, nil)
	if ok, _ := a.Allow("t:u"); !ok {
		t.Fatal("first request refused")
	}
	if ok, _ := b.Allow("t:u"); ok {
		t.Fatal("a second counter over the same store admitted past the limit")
	}
}

// A store that is down at boot does not stop the API: every request falls back
// to the replica's own count until it answers.
func TestRateLimitCountersBootWhenTheStoreDoesNotAnswer(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_RATE_LIMIT_STORE_ADDR", "127.0.0.1:1")
	t.Setenv("LOOP_RUNTIME_RATE_LIMIT_STORE_TLS", "false")
	counters, err := setupRateLimitCounters(quietLogger())
	if err != nil || counters == nil {
		t.Fatalf("got counters=%v err=%v, want a factory", counters != nil, err)
	}
	if ok, _ := counters("address", 1, time.Minute, nil).Allow("203.0.113.7"); !ok {
		t.Error("the first request was refused because the store is down")
	}
}

func TestRateLimitCountersRefuseAMalformedSetting(t *testing.T) {
	notPEM := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(notPEM, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string]map[string]string{
		"address without port": {"LOOP_RUNTIME_RATE_LIMIT_STORE_ADDR": "valkey"},
		"tls not a boolean":    {"LOOP_RUNTIME_RATE_LIMIT_STORE_ADDR": "valkey:6379", "LOOP_RUNTIME_RATE_LIMIT_STORE_TLS": "yes"},
		"ca file missing":      {"LOOP_RUNTIME_RATE_LIMIT_STORE_ADDR": "valkey:6379", "LOOP_RUNTIME_RATE_LIMIT_STORE_CA_FILE": "/nonexistent/ca.pem"},
		"ca file not PEM":      {"LOOP_RUNTIME_RATE_LIMIT_STORE_ADDR": "valkey:6379", "LOOP_RUNTIME_RATE_LIMIT_STORE_CA_FILE": notPEM},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("LOOP_RUNTIME_RATE_LIMIT_STORE_TLS", "")
			t.Setenv("LOOP_RUNTIME_RATE_LIMIT_STORE_CA_FILE", "")
			for k, v := range env {
				t.Setenv(k, v)
			}
			if _, err := setupRateLimitCounters(quietLogger()); err == nil {
				t.Error("a malformed setting was accepted")
			}
		})
	}
}

// The alert on store failures reads this counter, so every counter over the
// store exports its series at zero from the start, before any failure.
func TestRateLimitCountersExportTheirStoreErrorSeriesBeforeAnyError(t *testing.T) {
	srv := miniredis.RunT(t)
	t.Setenv("LOOP_RUNTIME_RATE_LIMIT_STORE_ADDR", srv.Addr())
	t.Setenv("LOOP_RUNTIME_RATE_LIMIT_STORE_TLS", "false")
	counters, err := setupRateLimitCounters(quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	const name = "store-error-series-probe"
	before := testutil.CollectAndCount(metrics.RateLimitStoreErrorsTotal)
	counters(name, 1, time.Minute, nil)
	if got := testutil.CollectAndCount(metrics.RateLimitStoreErrorsTotal); got != before+1 {
		t.Fatalf("got %d series after creating counter %q, want %d", got, name, before+1)
	}
	if got := testutil.ToFloat64(metrics.RateLimitStoreErrorsTotal.WithLabelValues(name)); got != 0 {
		t.Errorf("got %v errors for %q, want 0", got, name)
	}
}
