// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package config

import (
	"strings"
	"testing"
)

// Where loop-edge serves custom domains, the environment says so, and the renders stop
// asking the cell for a certificate for the customer's name (#991).
func TestCustomDomainTLSIsAtTheEdgeOnlyWhereTheEnvironmentSaysSo(t *testing.T) {
	cases := map[string]bool{"": false, "cell": false, "edge": true}
	for value, atEdge := range cases {
		t.Setenv("LOOP_RUNTIME_CLUSTER_ISSUER", "letsencrypt-prod")
		t.Setenv("LOOP_RUNTIME_CUSTOM_DOMAIN_TLS", value)
		cfg := Load()
		if err := cfg.Validate(); err != nil {
			t.Fatalf("LOOP_RUNTIME_CUSTOM_DOMAIN_TLS=%q: Validate: %v", value, err)
		}
		if got := cfg.CustomDomainTLSAtEdge(); got != atEdge {
			t.Errorf("LOOP_RUNTIME_CUSTOM_DOMAIN_TLS=%q: CustomDomainTLSAtEdge() = %v, want %v", value, got, atEdge)
		}
	}
}

// A misspelt value would silently keep the cell's certificates, the failure #991 is about.
func TestAnUnknownCustomDomainTLSModeStopsTheStart(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_CLUSTER_ISSUER", "letsencrypt-prod")
	t.Setenv("LOOP_RUNTIME_CUSTOM_DOMAIN_TLS", "Edge ")
	err := Load().Validate()
	if err == nil {
		t.Fatal("Validate accepted LOOP_RUNTIME_CUSTOM_DOMAIN_TLS=\"Edge \"")
	}
	if !strings.Contains(err.Error(), "LOOP_RUNTIME_CUSTOM_DOMAIN_TLS") {
		t.Errorf("the error does not name the variable: %v", err)
	}
}
