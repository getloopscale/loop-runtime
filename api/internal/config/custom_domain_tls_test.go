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
	cases := map[string]bool{"cell": false, "edge": true}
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

// Every API renders custom domains (builds, the domain provisioner, the scaler), so an
// environment that forgets the setting, or misspells it, must not start: a silent "cell"
// is the production 404 #991 is about.
func TestAStartWithoutAKnownCustomDomainTLSModeFails(t *testing.T) {
	for _, value := range []string{"", "Edge ", "cloudflare"} {
		t.Setenv("LOOP_RUNTIME_CLUSTER_ISSUER", "letsencrypt-prod")
		t.Setenv("LOOP_RUNTIME_CUSTOM_DOMAIN_TLS", value)
		err := Load().Validate()
		if err == nil {
			t.Fatalf("Validate accepted LOOP_RUNTIME_CUSTOM_DOMAIN_TLS=%q", value)
		}
		for _, want := range []string{"LOOP_RUNTIME_CUSTOM_DOMAIN_TLS", "edge", "cell"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("LOOP_RUNTIME_CUSTOM_DOMAIN_TLS=%q: the error does not name %q: %v", value, want, err)
			}
		}
	}
}
