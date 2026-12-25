// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopScale Authors

package unit

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// resolverScript runs infra/staging/edge/resolver.sh against the repository's checkout, with a
// fake systemctl that records its calls and reports the unit active when active is set.
type resolverScript struct {
	t                      *testing.T
	dir, bin, units, calls string
	health                 string
}

func newResolverScript(t *testing.T, healthy *atomic.Bool) *resolverScript {
	t.Helper()
	dir := t.TempDir()
	s := &resolverScript{t: t, dir: dir, bin: filepath.Join(dir, "bin", "loop-runtime-edge-resolver"),
		units: filepath.Join(dir, "units"), calls: filepath.Join(dir, "calls")}
	for _, d := range []string{filepath.Dir(s.bin), s.units, filepath.Join(dir, "etc")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "etc", "resolver.env"), []byte("EDGE_RESOLVER_LISTEN=127.0.0.1:9181\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	systemctl := fmt.Sprintf("#!/usr/bin/env bash\necho \"$*\" >> %q\n[[ $1 != is-active ]] || [[ -f %q ]]\n", s.calls, filepath.Join(dir, "active"))
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(systemctl), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !healthy.Load() {
			http.Error(w, "no routes index", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	}))
	t.Cleanup(srv.Close)
	s.health = srv.URL + "/healthz"
	return s
}

func (s *resolverScript) run(extra ...string) (string, error) {
	s.t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/edge/resolver.sh"), repoRoot())
	cmd.Env = append(os.Environ(),
		"EDGE_DIR="+filepath.Join(s.dir, "etc"), "EDGE_RESOLVER_BIN="+s.bin, "EDGE_RESOLVER_UNIT_DIR="+s.units,
		"EDGE_RESOLVER_SYSTEMCTL="+filepath.Join(s.dir, "systemctl"), "EDGE_RESOLVER_HEALTH_URL="+s.health,
		"EDGE_RESOLVER_HEALTH_SECONDS=4")
	cmd.Env = append(cmd.Env, extra...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (s *resolverScript) systemctlCalls() []string {
	s.t.Helper()
	data, err := os.ReadFile(s.calls)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		s.t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (s *resolverScript) markActive() {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, "active"), nil, 0o644); err != nil {
		s.t.Fatal(err)
	}
	if err := os.Remove(s.calls); err != nil && !os.IsNotExist(err) {
		s.t.Fatal(err)
	}
}

// The first run builds the commit's resolver, installs it with its unit, starts it and ends
// once it answers. A second run of the same commit, with the unit running, changes nothing.
func TestTheResolverScriptInstallsTheCommitsResolverAndRestartsItOnlyWhenItChanged(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	s := newResolverScript(t, &healthy)

	if out, err := s.run(); err != nil {
		t.Fatalf("first run: %v\n%s", err, out)
	}
	if info, err := os.Stat(s.bin); err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("the resolver binary was not installed as an executable: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.units, "loop-runtime-edge-resolver.service")); err != nil {
		t.Fatalf("the unit was not installed: %v", err)
	}
	if got := strings.Join(s.systemctlCalls(), ";"); !strings.Contains(got, "daemon-reload") || !strings.Contains(got, "restart loop-runtime-edge-resolver.service") {
		t.Fatalf("systemctl calls %q, want a daemon-reload and a restart", got)
	}

	s.markActive()
	if out, err := s.run(); err != nil {
		t.Fatalf("second run: %v\n%s", err, out)
	}
	if got := strings.Join(s.systemctlCalls(), ";"); strings.Contains(got, "restart") || strings.Contains(got, "daemon-reload") {
		t.Fatalf("an unchanged, running resolver was touched: %q", got)
	}

	if out, err := s.run("EDGE_RESOLVER_RESTART=1"); err != nil {
		t.Fatalf("run asked to restart: %v\n%s", err, out)
	}
	if got := strings.Join(s.systemctlCalls(), ";"); !strings.Contains(got, "restart loop-runtime-edge-resolver.service") {
		t.Fatalf("EDGE_RESOLVER_RESTART=1 did not restart the resolver: %q", got)
	}
}

// A resolver that never reads the routes store refuses every custom domain, so the script
// fails, and says where to look.
func TestTheResolverScriptFailsWhenTheResolverNeverAnswers(t *testing.T) {
	var healthy atomic.Bool
	s := newResolverScript(t, &healthy)

	out, err := s.run()

	if err == nil {
		t.Fatalf("a resolver that never answered exited 0\n%s", out)
	}
	if !strings.Contains(out, "journalctl -u loop-runtime-edge-resolver.service") {
		t.Fatalf("the failure does not say where to look: %s", out)
	}
}
