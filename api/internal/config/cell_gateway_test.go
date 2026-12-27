// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package config

import (
	"strings"
	"testing"
	"time"
)

// A cell gateway with an address must name every credential file and the trust domain,
// and a lease and batch it can serve; without an address it is off and asks for nothing.
func TestValidateRefusesACellGatewayItCannotServe(t *testing.T) {
	full := CellGatewayConfig{Addr: ":8443", CertFile: "c", KeyFile: "k", ClientCAFile: "ca", TrustDomain: "cells.test", Lease: time.Minute, MaxBatch: 16, MaxConnectionAge: time.Minute,
		RunOutputsBucket: "run-outputs", RunOutputMaxBytes: 64 << 20}
	cases := map[string]struct {
		mutate func(*CellGatewayConfig)
		want   string
	}{
		"no key file":       {func(g *CellGatewayConfig) { g.KeyFile = "" }, "LOOP_RUNTIME_CELL_GATEWAY_KEY_FILE"},
		"no client CA":      {func(g *CellGatewayConfig) { g.ClientCAFile = "" }, "LOOP_RUNTIME_CELL_GATEWAY_CLIENT_CA_FILE"},
		"no cert file":      {func(g *CellGatewayConfig) { g.CertFile = "" }, "LOOP_RUNTIME_CELL_GATEWAY_CERT_FILE"},
		"no trust domain":   {func(g *CellGatewayConfig) { g.TrustDomain = "" }, "LOOP_RUNTIME_CELL_GATEWAY_TRUST_DOMAIN"},
		"short lease":       {func(g *CellGatewayConfig) { g.Lease = 500 * time.Millisecond }, "lease"},
		"no batch":          {func(g *CellGatewayConfig) { g.MaxBatch = 0 }, "max batch"},
		"huge batch":        {func(g *CellGatewayConfig) { g.MaxBatch = 1001 }, "max batch"},
		"short connections": {func(g *CellGatewayConfig) { g.MaxConnectionAge = 500 * time.Millisecond }, "max connection age"},
		"no outputs bucket": {func(g *CellGatewayConfig) { g.RunOutputsBucket = "" }, "LOOP_RUNTIME_RUN_OUTPUTS_BUCKET"},
		"no output size":    {func(g *CellGatewayConfig) { g.RunOutputMaxBytes = 0 }, "LOOP_RUNTIME_RUN_OUTPUT_MAX_BYTES"},
	}
	for name, c := range cases {
		g := full
		c.mutate(&g)
		if err := g.validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: validate = %v, want a refusal naming %s", name, err, c.want)
		}
	}
	if err := full.validate(); err != nil {
		t.Fatalf("full config: %v", err)
	}
	if err := (CellGatewayConfig{}).validate(); err != nil {
		t.Fatalf("gateway off: %v", err)
	}
}

func TestLoadReadsTheCellGateway(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_CELL_GATEWAY_ADDR", ":8443")
	t.Setenv("LOOP_RUNTIME_CELL_GATEWAY_LEASE", "45s")
	t.Setenv("LOOP_RUNTIME_CELL_GATEWAY_MAX_BATCH", "4")
	t.Setenv("LOOP_RUNTIME_CELL_GATEWAY_MAX_CONNECTION_AGE", "90s")
	t.Setenv("LOOP_RUNTIME_RUN_OUTPUTS_BUCKET", "run-outputs")
	g := Load().CellGateway
	if g.Addr != ":8443" || g.Lease != 45*time.Second || g.MaxBatch != 4 || g.MaxConnectionAge != 90*time.Second ||
		g.RunOutputsBucket != "run-outputs" || g.RunOutputMaxBytes != 64<<20 {
		t.Fatalf("CellGateway = %+v", g)
	}
}
