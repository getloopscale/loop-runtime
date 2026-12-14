// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/json"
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

// Grafana's admin logs in with grafana-admin-user, or with grafana-admin-email, and
// grafana-admin-password of the platform secret. The seed makes all three where the
// secret has none and keeps them on later runs, so a cluster built from nothing has a
// login, and the email is not Grafana's default admin@localhost.
func TestTheSeedMakesTheGrafanaAdminLoginAndKeepsIt(t *testing.T) {
	h := newIssuedKeysHarness(t, `{}`)
	runPlatformSeed(t, h)
	first := h.secret()
	for _, key := range []string{"grafana-admin-user", "grafana-admin-password"} {
		if len(first[key]) < 32 {
			t.Fatalf("%s has %d characters, want at least 32", key, len(first[key]))
		}
		if first[key] == "admin" {
			t.Fatalf("%s is admin", key)
		}
	}
	email := first["grafana-admin-email"]
	local, domain, ok := strings.Cut(email, "@")
	if !ok || len(local) < 32 || domain == "" || email == "admin@localhost" {
		t.Fatalf("grafana-admin-email = %q, want a random local part of at least 32 characters and a domain", email)
	}
	runPlatformSeed(t, h)
	again := h.secret()
	for _, key := range []string{"grafana-admin-user", "grafana-admin-password", "grafana-admin-email"} {
		if again[key] != first[key] {
			t.Errorf("%s changed on a second run", key)
		}
	}
}

// The staging host pins its own login in platform-issued-keys.json. Written after the
// seed on every deploy, it replaces the generated one and a later seed leaves it alone,
// so every rebuild starts Grafana with the same login.
func TestAPinnedGrafanaAdminLoginOutlivesTheSeed(t *testing.T) {
	h := newIssuedKeysHarness(t, `{}`)
	pinned := map[string]string{"grafana-admin-user": "pinned-login-for-test", "grafana-admin-password": "pinned-password-for-test", "grafana-admin-email": "pinned@example.test"}
	data, err := json.Marshal(pinned)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	for run := 0; run < 2; run++ {
		runPlatformSeed(t, h)
		if out, err := h.run(); err != nil {
			t.Fatalf("run %d: platform-issued-keys.sh: %v\n%s", run, err, out)
		}
		got := h.secret()
		for key, want := range pinned {
			if got[key] != want {
				t.Errorf("run %d: %s = %q, want the pinned value", run, key, got[key])
			}
		}
	}
}
