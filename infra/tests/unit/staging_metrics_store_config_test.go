// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Alert rules reached staging only when somebody ran install.sh by hand, so a merged rule
// was not evaluated and nothing said so (#599). The deploy now sends the commit's
// configuration to the metrics store: push-config.sh on the staging host, load-config.sh on
// the store.

func (h *deployHarness) metricsStorePush(exit string) string {
	h.t.Helper()
	dir := h.t.TempDir()
	pushed := filepath.Join(dir, "pushed")
	push := filepath.Join(dir, "push")
	if err := os.WriteFile(push, []byte(fmt.Sprintf("#!/usr/bin/env bash\ngit rev-parse HEAD >> %q\nexit %s\n", pushed, exit)), 0o755); err != nil {
		h.t.Fatal(err)
	}
	h.extraEnv = append(h.extraEnv, "DEPLOY_METRICS_STORE_CMD="+push)
	return pushed
}

func TestStagingDeployLoadsTheCommitsAlertRules(t *testing.T) {
	h := newDeployHarness(t)
	pushed := h.metricsStorePush("0")
	sha := h.commit(stagingPins + "# a new alert\n")
	h.artifactsRun("completed", "success")

	out, err := h.deploy()

	if err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	if got := appliedFiles(t, pushed); !slices.Equal(got, []string{sha}) {
		t.Errorf("the store got the configuration of %v, want %s once\n%s", got, sha, out)
	}
}

func TestStagingDeployFailsWhenTheMetricsStoreRefusesTheRules(t *testing.T) {
	h := newDeployHarness(t)
	h.metricsStorePush("1")
	h.commit(stagingPins + "# a rule the store refuses\n")
	h.artifactsRun("completed", "success")

	out, err := h.deploy()

	if err == nil {
		t.Fatalf("rules that did not load exited 0\n%s", out)
	}
	if got := strings.Join(h.github.contexts(), ","); got != "staging/deploy=pending,staging/deploy=failure" {
		t.Errorf("statuses %s, want pending then failure", got)
	}
	if got := h.validatedCommits(); len(got) != 0 {
		t.Errorf("validated %v against another commit's alert rules", got)
	}
}

// storeHost stands in for the store: its directory as install.sh leaves it, and a docker and
// a curl that record their calls. docker exits dockerExit, which is how promtool refuses.
type storeHost struct {
	t     *testing.T
	dir   string
	calls string
	bin   string
}

func newStoreHost(t *testing.T, dockerExit string) *storeHost {
	t.Helper()
	s := &storeHost{t: t, dir: filepath.Join(t.TempDir(), "store"), bin: t.TempDir()}
	s.calls = filepath.Join(s.bin, "calls")
	compose, err := os.ReadFile(filepath.Join(repoRoot(), "infra/staging/metrics-store/compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"compose.yaml":           string(compose),
		"secrets/resend-api-key": "kept",
		"prometheus.yml":         "old",
		"alertmanager.yml":       "old",
		"blackbox.yml":           "old",
		"rules/kept.yml":         "old",
		"rules/removed.yml":      "old",
	} {
		s.write(filepath.Join(s.dir, name), content, 0o644)
	}
	s.write(filepath.Join(s.bin, "docker"), fmt.Sprintf("#!/usr/bin/env bash\necho \"docker $*\" >> %q\n[[ $1 == run ]] && exit %s\nexit 0\n", s.calls, dockerExit), 0o755)
	s.write(filepath.Join(s.bin, "curl"), fmt.Sprintf("#!/usr/bin/env bash\necho \"curl $*\" >> %q\n", s.calls), 0o755)
	return s
}

func (s *storeHost) write(path, content string, mode os.FileMode) {
	s.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		s.t.Fatal(err)
	}
}

func (s *storeHost) read(name string) string {
	s.t.Helper()
	b, err := os.ReadFile(filepath.Join(s.dir, name))
	if os.IsNotExist(err) {
		return "(absent)"
	}
	if err != nil {
		s.t.Fatal(err)
	}
	return string(b)
}

func (s *storeHost) load(bundle io.Reader) (string, error) {
	s.t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/metrics-store/load-config.sh"))
	cmd.Env = append(os.Environ(), "PATH="+s.bin+":"+os.Getenv("PATH"), "METRICS_STORE_DIR="+s.dir)
	cmd.Stdin = bundle
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func storeBundle(t *testing.T, extra ...*tar.Header) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, name := range []string{"prometheus.yml", "alertmanager.yml", "blackbox.yml", "rules/kept.yml", "rules/added.yml"} {
		extra = append(extra, &tar.Header{Name: name, Mode: 0o644, Size: 3, Typeflag: tar.TypeReg})
	}
	for _, h := range extra {
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := w.Write([]byte("new")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &b
}

func TestMetricsStoreLoadsTheConfigurationItIsSent(t *testing.T) {
	s := newStoreHost(t, "0")

	out, err := s.load(storeBundle(t))

	if err != nil {
		t.Fatalf("load-config.sh: %v\n%s", err, out)
	}
	for name, want := range map[string]string{
		"prometheus.yml": "new", "alertmanager.yml": "new", "blackbox.yml": "new",
		"rules/kept.yml": "new", "rules/added.yml": "new", "rules/removed.yml": "(absent)",
		"secrets/resend-api-key": "kept",
	} {
		if got := s.read(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	calls, _ := os.ReadFile(s.calls)
	for _, port := range []string{"10.77.0.1:9090", "127.0.0.1:9093", "127.0.0.1:9115"} {
		if !strings.Contains(string(calls), "http://"+port+"/-/reload") {
			t.Errorf("nothing reloaded %s:\n%s", port, calls)
		}
	}
	if strings.Contains(string(calls), "docker compose") {
		t.Errorf("a deploy must not recreate the store's containers:\n%s", calls)
	}
}

func TestMetricsStoreKeepsItsConfigurationWhenItRefusesTheNewOne(t *testing.T) {
	for _, tc := range []struct {
		name, dockerExit string
		extra            []*tar.Header
	}{
		{"promtool refuses it", "1", nil},
		{"it holds a link", "0", []*tar.Header{{Name: "rules/link.yml", Linkname: "../../store/secrets/resend-api-key", Typeflag: tar.TypeSymlink}}},
		{"it holds another file", "0", []*tar.Header{{Name: "compose.yaml", Mode: 0o644, Size: 3, Typeflag: tar.TypeReg}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStoreHost(t, tc.dockerExit)
			out, err := s.load(storeBundle(t, tc.extra...))
			if err == nil {
				t.Fatalf("load-config.sh exited 0\n%s", out)
			}
			if s.read("rules/kept.yml") != "old" || s.read("rules/added.yml") != "(absent)" || s.read("prometheus.yml") != "old" {
				t.Errorf("the running configuration changed\n%s", out)
			}
			if calls, _ := os.ReadFile(s.calls); strings.Contains(string(calls), "/-/reload") {
				t.Errorf("the store was reloaded:\n%s", calls)
			}
		})
	}
}

func TestStagingHostSendsTheRenderedRulesToTheStore(t *testing.T) {
	for _, tool := range []string{"python3", "helm"} {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("CI") != "" {
				t.Fatalf("%s is not on PATH, and CI must render the store's rules", tool)
			}
			t.Skipf("%s is not on PATH", tool)
		}
	}
	bin, host := t.TempDir(), t.TempDir()
	sent, args := filepath.Join(bin, "sent.tar"), filepath.Join(bin, "args")
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(fmt.Sprintf("#!/usr/bin/env bash\necho \"$*\" > %q\ncat > %q\n", args, sent)), 0o755); err != nil {
		t.Fatal(err)
	}
	push := func() (string, error) {
		cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/metrics-store/push-config.sh"))
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "METRICS_STORE_KEY_DIR="+host)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	if out, err := push(); err == nil || !strings.Contains(out, "install.sh") {
		t.Errorf("without the key: err %v, want a failure that names install.sh\n%s", err, out)
	}

	for _, name := range []string{"metrics-store-key", "metrics-store-known-hosts"} {
		if err := os.WriteFile(filepath.Join(host, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := push(); err != nil {
		t.Fatalf("push-config.sh: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(sent)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for r := tar.NewReader(bytes.NewReader(raw)); ; {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, strings.TrimPrefix(h.Name, "./"))
	}
	for _, want := range []string{"prometheus.yml", "alertmanager.yml", "blackbox.yml", "rules/capacity.yml", "rules/admission-policies.yml", "rules/staging-rebuild.yml"} {
		if !slices.Contains(names, want) {
			t.Errorf("the store was not sent %s: %v", want, names)
		}
	}
	if got, _ := os.ReadFile(args); !strings.Contains(string(got), "StrictHostKeyChecking=yes") {
		t.Errorf("ssh ran without checking the store's host key: %s", got)
	}
}
