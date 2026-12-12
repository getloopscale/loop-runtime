// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// pulumiSrcDir returns the absolute path to the Pulumi source directory.
func pulumiSrcDir() string {
	_, thisFile, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(thisFile), "..", "..", "pulumi", "src")
}

// TestTunnelCatchAllRoutesToTraefik verifies that the CF Tunnel ingress config
// routes ALL traffic to Traefik (not http_status:404) to support custom domains.
// MEET-2026-04-05-033 Blocker B1: catch-all must send traffic to Traefik.
func TestTunnelCatchAllRoutesToTraefik(t *testing.T) {
	tunnelPath := filepath.Join(pulumiSrcDir(), "providers", "cloudflare", "tunnel.ts")
	data, err := os.ReadFile(tunnelPath)
	if err != nil {
		t.Fatalf("cannot read tunnel.ts: %v", err)
	}
	content := string(data)

	// The catch-all rule (last ingress rule, no hostname) must route to Traefik,
	// NOT return http_status:404. Custom domains CNAME to cname.{baseDomain},
	// which needs the catch-all to forward to Traefik for Host() matching.
	if strings.Contains(content, `service: "http_status:404"`) {
		t.Error("tunnel.ts catch-all routes to http_status:404 — custom domains will fail.\n" +
			"The catch-all ingress rule must route to Traefik (config.traefikService).\n" +
			"See: MEET-2026-04-05-033, docs/plans/custom-domains-design.md §6.2")
	}
}

// TestTunnelHasCnameDnsRecord verifies that the tunnel creates a
// Wildcard DNS record covers all subdomains including cname.{baseDomain}.
// Custom domain users CNAME to cname.{baseDomain} which resolves via wildcard.
// A separate explicit cname record was removed because CF rejects creating
// an explicit CNAME when a wildcard already covers the same host.
func TestTunnelHasWildcardDnsRecord(t *testing.T) {
	tunnelPath := filepath.Join(pulumiSrcDir(), "providers", "cloudflare", "tunnel.ts")
	data, err := os.ReadFile(tunnelPath)
	if err != nil {
		t.Fatalf("cannot read tunnel.ts: %v", err)
	}
	content := string(data)

	// Must have wildcard *.{baseDomain} CNAME
	if !strings.Contains(content, "*.${config.baseDomain}") {
		t.Error("tunnel.ts missing wildcard *.{baseDomain} DNS record.\n" +
			"This covers all subdomains including cname.{baseDomain} for custom domains.")
	}

	// The wildcard record must be named loop-runtime-tunnel-dns
	if !strings.Contains(content, `"loop-runtime-tunnel-dns"`) {
		t.Error("tunnel.ts missing loop-runtime-tunnel-dns DNS record resource")
	}
}
