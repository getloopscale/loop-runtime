// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func stagingEdgeHosts(t *testing.T) []string {
	t.Helper()
	task, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatalf("read taskfiles/staging.yml: %v", err)
	}
	hosts := regexp.MustCompile(`(?m)^\s*EDGE_HOSTS:\s*(\S+)\s*$`).FindSubmatch(task)
	if hosts == nil {
		t.Fatal("taskfiles/staging.yml declares no EDGE_HOSTS")
	}
	return strings.Split(string(hosts[1]), ",")
}

// Staging's Grafana has a host of its own. Traefik routes it only once the edge serves
// it: a host missing from EDGE_HOSTS gets no certificate and no site.
func TestStagingEdgeServesTheGrafanaHost(t *testing.T) {
	for _, h := range stagingEdgeHosts(t) {
		if h == "grafana.staging.getloopscale.com" {
			return
		}
	}
	t.Errorf("EDGE_HOSTS = %v, missing grafana.staging.getloopscale.com", stagingEdgeHosts(t))
}

// The metrics store (infra/staging/metrics-store) listens on its end of the WireGuard
// tunnel only, and Grafana reads it from inside the core cluster. Nothing on the public
// edge may name it: no public hostname for it, and no Caddy site that proxies to its
// address or port.
func TestTheStagingEdgeDoesNotExposeTheMetricsStore(t *testing.T) {
	for _, h := range stagingEdgeHosts(t) {
		for _, word := range []string{"prometheus", "metrics"} {
			if strings.Contains(h, word) {
				t.Errorf("EDGE_HOSTS has %s: the metrics store has no public hostname", h)
			}
		}
	}
	caddyfile, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "staging", "edge", "Caddyfile"))
	if err != nil {
		t.Fatalf("read the edge Caddyfile: %v", err)
	}
	for _, line := range strings.Split(string(caddyfile), "\n") {
		code := strings.TrimSpace(line)
		if strings.HasPrefix(code, "#") {
			continue
		}
		for _, needle := range []string{"10.77.0.1", ":9090", "metrics-store"} {
			if strings.Contains(code, needle) {
				t.Errorf("the edge Caddyfile names the metrics store (%s): %q", needle, code)
			}
		}
	}
}

// Grafana's admin logs in with grafana-admin-password of the platform secret. The seed
// makes one where the secret has none, and keeps it on later runs; a host that keeps its
// own value in platform-issued-keys.json writes it over the generated one.
func TestTheSeedMakesTheGrafanaAdminPasswordAndKeepsIt(t *testing.T) {
	h := newIssuedKeysHarness(t, `{}`)
	runPlatformSeed(t, h)
	first := h.secret()["grafana-admin-password"]
	if len(first) < 32 {
		t.Fatalf("grafana-admin-password has %d characters, want at least 32", len(first))
	}
	runPlatformSeed(t, h)
	if h.secret()["grafana-admin-password"] != first {
		t.Error("grafana-admin-password changed on a second run")
	}
}
