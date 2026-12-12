// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"strings"
	"testing"
)

// The client address has to survive every hop to the API, whose pre-auth limit counts per
// address (#416), and to Traefik, whose rate limits do too (#393). On staging the hops are
// Caddy, the emulator's ALB (which passes X-Forwarded-For on as it got it), kube-proxy on a
// core node, Traefik, and, for the dashboard, loop-console's /engine proxy.

// Traefik drops X-Forwarded-For and X-Real-IP from a peer it does not trust. Behind the ALB
// its peer is a core node (the VPC) or a node's pod gateway (the pod range).
func TestTheStagingTraefikTrustsTheForwardedHeadersOfItsBalancer(t *testing.T) {
	alb := readRepoFile(t, "infra", "helm", "traefik", "values-alb.yaml.gotmpl")
	if !regexp.MustCompile(`(?s)websecure:\s+forwardedHeaders:\s+trustedIPs: \{\{ .*traefik\.forwardedHeadersTrustedIPs`).MatchString(alb) {
		t.Error("values-alb.yaml.gotmpl does not set ports.websecure.forwardedHeaders.trustedIPs from traefik.forwardedHeadersTrustedIPs")
	}
	env := readRepoFile(t, "infra", "helmfile", "environments", "staging.yaml")
	if !regexp.MustCompile(`(?m)^traefik:\n(?:\s+#.*\n)*\s+forwardedHeadersTrustedIPs: \["10\.40\.0\.0/16", "100\.64\.0\.0/16"\]$`).MatchString(env) {
		t.Error("staging.yaml does not trust the VPC and the pod range for Traefik's forwarded headers")
	}
}

// loop-console reads the client from X-Real-IP before X-Forwarded-For (chimw.RealIP), and
// Traefik fills X-Real-IP with its own peer when the request has none. The edge therefore
// writes the viewer's address there, and drops True-Client-IP, which chimw.RealIP reads
// first and a viewer could otherwise set.
func TestTheEdgeSendsTheViewersAddressInXRealIP(t *testing.T) {
	caddy := readRepoFile(t, "infra", "staging", "edge", "Caddyfile")
	start := strings.Index(caddy, "{$EDGE_HOSTS} {")
	if start < 0 {
		t.Fatal("the Caddyfile has no {$EDGE_HOSTS} site")
	}
	end := strings.Index(caddy[start:], "\n}\n")
	site := caddy[start : start+end]
	for _, want := range []string{"header_up X-Real-IP {remote_host}", "header_up -True-Client-IP"} {
		if !strings.Contains(site, want) {
			t.Errorf("the {$EDGE_HOSTS} site lacks %q", want)
		}
	}
}

// The API believes X-Forwarded-For only from a trusted peer. Its peers are Traefik and
// loop-console, both pods of the core cluster.
func TestTheStagingAPITrustsTheCorePodsAsProxies(t *testing.T) {
	values := readRepoFile(t, "infra", "helmfile", "values", "staging", "loop-runtime-api.yaml.gotmpl")
	if !regexp.MustCompile(`(?m)^\s+loopRuntimeTrustedProxyCidrs: "100\.64\.0\.0/16"$`).MatchString(values) {
		t.Error("the staging API does not trust the core pod range 100.64.0.0/16 as proxies")
	}
}
