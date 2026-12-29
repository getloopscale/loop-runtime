// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Alert rules reached staging only when somebody ran install.sh by hand, so a merged rule
// was not evaluated and nothing said so (#599). The deploy now sends the commit's
// rules to the metrics store: push-rules.sh on the staging host, load-rules.sh on the store.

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
		t.Errorf("the store got the rules of %v, want %s once\n%s", got, sha, out)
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

// The step used to be skipped when the script was missing, which left the deploy green with
// another commit's rules.
func TestStagingDeployFailsWhenTheCommitCannotLoadItsRules(t *testing.T) {
	h := newDeployHarness(t)
	h.extraEnv = append(h.extraEnv, "DEPLOY_METRICS_STORE_CMD=")
	h.commit(stagingPins + "# no push-rules.sh\n")
	h.artifactsRun("completed", "success")

	out, err := h.deploy()

	if err == nil || !strings.Contains(out, "push-rules.sh") {
		t.Fatalf("err = %v, want a failure that names push-rules.sh\n%s", err, out)
	}
	if got := strings.Join(h.github.contexts(), ","); got != "staging/deploy=pending,staging/deploy=failure" {
		t.Errorf("statuses %s, want pending then failure", got)
	}
}

var scriptBesideIt = regexp.MustCompile(`\$HERE/([A-Za-z0-9_-]+\.(?:sh|py|yml|yaml))`)

// No test runs install.sh, since it needs both hosts, so a script it calls could be missing
// from a commit and only an operator would find out, halfway through.
func TestMetricsStoreScriptsFindTheFilesTheyCall(t *testing.T) {
	dir := filepath.Join(repoRoot(), "infra/staging/metrics-store")
	for script, atLeast := range map[string]int{"install.sh": 5, "push-rules.sh": 1, "write-rules.sh": 1} {
		raw, err := os.ReadFile(filepath.Join(dir, script))
		if err != nil {
			t.Error(err)
			continue
		}
		named := map[string]bool{}
		for _, m := range scriptBesideIt.FindAllStringSubmatch(string(raw), -1) {
			named[m[1]] = true
			if _, err := os.Stat(filepath.Join(dir, m[1])); err != nil {
				t.Errorf("%s uses a file that does not exist: %v", script, err)
			}
		}
		if len(named) < atLeast {
			t.Errorf("%s names %d files beside it, want at least %d: the pattern no longer matches", script, len(named), atLeast)
		}
	}
}

// storeHost stands in for the store: its directory as install.sh leaves it, a promtool that
// exits promtoolExit and a curl whose reload exits reloadExit. load-rules.sh takes no setting
// from its environment, since it runs for whoever holds the key, so the copy under test has
// its constants replaced.
type storeHost struct {
	t      *testing.T
	dir    string
	calls  string
	loader string
}

func newStoreHost(t *testing.T, promtoolExit, reloadExit string) *storeHost {
	t.Helper()
	root := t.TempDir()
	s := &storeHost{t: t, dir: filepath.Join(root, "store"), calls: filepath.Join(root, "calls"), loader: filepath.Join(root, "load-rules.sh")}
	s.write(filepath.Join(s.dir, "promtool"), fmt.Sprintf("#!/usr/bin/env bash\nexit %s\n", promtoolExit), 0o755)
	s.write(filepath.Join(root, "bin", "curl"), fmt.Sprintf("#!/usr/bin/env bash\necho \"$*\" >> %q\n[[ \"$*\" == */-/reload ]] && exit %s\nexit 0\n", s.calls, reloadExit), 0o755)
	for name, content := range map[string]string{
		"prometheus.yml": "old", "secrets/resend-api-key": "kept", "rules/kept.yml": "old", "rules/removed.yml": "old",
	} {
		s.write(filepath.Join(s.dir, name), content, 0o644)
	}
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "infra/staging/metrics-store/load-rules.sh"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(raw)
	for old, replacement := range map[string]string{
		"DIR=/opt/loop-runtime-metrics-store\n": "DIR=" + s.dir + "\n",
		"export PATH=":                          "export PATH=" + filepath.Join(root, "bin") + ":",
	} {
		if strings.Count(script, old) != 1 {
			t.Fatalf("load-rules.sh holds %q %d times, want once", old, strings.Count(script, old))
		}
		script = strings.Replace(script, old, replacement, 1)
	}
	s.write(s.loader, script, 0o755)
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

// files returns everything under the store's directory, by path.
func (s *storeHost) files() map[string]string {
	s.t.Helper()
	found := map[string]string{}
	err := filepath.WalkDir(s.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() == "promtool" {
			return err
		}
		b, err := os.ReadFile(path)
		rel, _ := filepath.Rel(s.dir, path)
		found[rel] = string(b)
		return err
	})
	if err != nil {
		s.t.Fatal(err)
	}
	return found
}

// load runs the loader as sshd runs a login shell, with a command nobody should get to run.
func (s *storeHost) load(rules io.Reader) (string, error) {
	s.t.Helper()
	cmd := exec.Command(s.loader, "-c", "touch "+filepath.Join(s.dir, "ran"))
	cmd.Stdin = rules
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func ruleTar(t *testing.T, extra ...*tar.Header) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, name := range []string{"kept.yml", "added.yml"} {
		extra = append(extra, &tar.Header{Name: name, Mode: 0o644, Size: 3, Typeflag: tar.TypeReg})
	}
	for _, h := range extra {
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := w.Write(bytes.Repeat([]byte("new"), int(h.Size)/3)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &b
}

func TestMetricsStoreReplacesOnlyItsRules(t *testing.T) {
	s := newStoreHost(t, "0", "0")

	out, err := s.load(ruleTar(t))

	if err != nil {
		t.Fatalf("load-rules.sh: %v\n%s", err, out)
	}
	want := map[string]string{
		"prometheus.yml": "old", "secrets/resend-api-key": "kept", "rules/kept.yml": "new", "rules/added.yml": "new",
	}
	if got := s.files(); !maps.Equal(got, want) {
		t.Errorf("the store holds %v, want %v", got, want)
	}
	if calls, _ := os.ReadFile(s.calls); !strings.Contains(string(calls), "-X POST http://10.77.0.1:9090/-/reload") {
		t.Errorf("Prometheus was not reloaded:\n%s", calls)
	}
}

func TestMetricsStoreKeepsItsRulesWhenItRefusesTheNewOnes(t *testing.T) {
	regular := func(name string, size int64) *tar.Header {
		return &tar.Header{Name: name, Mode: 0o644, Size: size, Typeflag: tar.TypeReg}
	}
	for _, tc := range []struct {
		name, promtoolExit, reloadExit string
		extra                          []*tar.Header
	}{
		{"promtool refuses them", "1", "0", nil},
		{"Prometheus refuses to load them", "0", "22", nil},
		{"one is a link", "0", "0", []*tar.Header{{Name: "link.yml", Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink}}},
		{"one is another configuration", "0", "0", []*tar.Header{regular("compose.yaml", 3)}},
		{"one is in a directory", "0", "0", []*tar.Header{{Name: "sub/", Mode: 0o755, Typeflag: tar.TypeDir}, regular("sub/x.yml", 3)}},
		{"one leaves the directory", "0", "0", []*tar.Header{regular("../../prometheus.yml", 3)}},
		{"they are larger than any rule set", "0", "0", []*tar.Header{regular("huge.yml", 6<<20)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStoreHost(t, tc.promtoolExit, tc.reloadExit)
			before := s.files()
			out, err := s.load(ruleTar(t, tc.extra...))
			if err == nil {
				t.Fatalf("load-rules.sh exited 0\n%s", out)
			}
			if after := s.files(); !maps.Equal(after, before) {
				t.Errorf("the store changed from %v to %v\n%s", before, after, out)
			}
		})
	}
}

// find lists a large input in more than a pipe holds. A check that stopped reading at the
// first name that is not a rule file left find to die of SIGPIPE on its next write, and
// pipefail turned the refusal into a pass: the file was loaded.
func TestMetricsStoreRefusesAFileThatIsNotARuleFileAmongManyThatAre(t *testing.T) {
	s := newStoreHost(t, "0", "0")
	before := s.files()
	var extra []*tar.Header
	for i := range 3000 {
		// Names as long as a plain tar header takes, so that find writes about 360 KiB.
		name := fmt.Sprintf("%s-%04d.yml", strings.Repeat("r", 86), i)
		if i%10 == 0 {
			name = strings.TrimSuffix(name, ".yml") + ".txt"
		}
		extra = append(extra, &tar.Header{Name: name, Mode: 0o644, Size: 3, Typeflag: tar.TypeReg})
	}

	out, err := s.load(ruleTar(t, extra...))

	if err == nil || !strings.Contains(out, "not a rule file") {
		t.Fatalf("err = %v, want a refusal that names a file that is not a rule file\n%s", err, out)
	}
	if after := s.files(); !maps.Equal(after, before) {
		t.Errorf("the store changed from %v to %v", before, after)
	}
}

// A listing that fails is no listing: the rules it did not show are not known to be rule files.
func TestMetricsStoreRefusesTheRulesWhenItCannotListThem(t *testing.T) {
	s := newStoreHost(t, "0", "0")
	find, err := exec.LookPath("find")
	if err != nil {
		t.Fatal(err)
	}
	// It lists what is there and then fails, for the one listing of the rule files.
	s.write(filepath.Join(filepath.Dir(s.dir), "bin", "find"),
		fmt.Sprintf("#!/usr/bin/env bash\n%q \"$@\"\n[[ \"$2 $3\" != \"-type f\" ]]\n", find), 0o755)
	before := s.files()

	out, err := s.load(ruleTar(t))

	if err == nil {
		t.Fatalf("load-rules.sh exited 0 with a listing that failed\n%s", out)
	}
	if after := s.files(); !maps.Equal(after, before) {
		t.Errorf("the store changed from %v to %v\n%s", before, after, out)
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
	store := newLoadedStore(t, sent, "")
	push := func() (string, error) {
		cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/metrics-store/push-rules.sh"))
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "METRICS_STORE_KEY_DIR="+host,
			"METRICS_STORE_URL="+store.URL, "METRICS_STORE_CHECK_SECONDS=2")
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
		t.Fatalf("push-rules.sh: %v\n%s", err, out)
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
	for _, want := range []string{"tenant-apps.yml", "capacity.yml", "admission-policies.yml", "staging-rebuild.yml"} {
		if !slices.Contains(names, want) {
			t.Errorf("the store was not sent %s: %v", want, names)
		}
	}
	if got, _ := os.ReadFile(args); !strings.Contains(string(got), "StrictHostKeyChecking=yes") || !strings.Contains(string(got), " loop-runtime-rules@10.77.0.1") {
		t.Errorf("ssh did not go to the rules account, or ran without checking the store's host key: %s", got)
	}
}

// loadedStore answers /api/v1/rules with the groups of the rule files the fake ssh received,
// as the store reports them once it loaded them; drop names a group or a rule it did not load.
func newLoadedStore(t *testing.T, sent, drop string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/rules" {
			http.NotFound(w, r)
			return
		}
		type rule struct {
			Name string `json:"name"`
		}
		type group struct {
			Name  string `json:"name"`
			File  string `json:"file"`
			Rules []rule `json:"rules"`
		}
		groups := []group{}
		raw, err := os.ReadFile(sent)
		if err == nil {
			for tr := tar.NewReader(bytes.NewReader(raw)); ; {
				h, err := tr.Next()
				if err != nil {
					break
				}
				body, _ := io.ReadAll(tr)
				var file struct {
					Groups []struct {
						Name  string `yaml:"name"`
						Rules []struct {
							Record string `yaml:"record"`
							Alert  string `yaml:"alert"`
						} `yaml:"rules"`
					} `yaml:"groups"`
				}
				if yaml.Unmarshal(body, &file) != nil {
					continue
				}
				for _, g := range file.Groups {
					if g.Name == drop {
						continue
					}
					served := group{Name: g.Name, File: "/etc/prometheus/rules/" + strings.TrimPrefix(h.Name, "./")}
					for _, r := range g.Rules {
						if name := r.Record + r.Alert; name != drop {
							served.Rules = append(served.Rules, rule{Name: name})
						}
					}
					groups = append(groups, served)
				}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"groups": groups}})
	}))
	t.Cleanup(server.Close)
	return server
}

// A rule file the deploy sent is not evaluated until the store serves its groups. On
// 2026-12-20 staging's store lacked the loop-runtime-cells group for a day, so placement ran
// on its fallback and the capacity alerts did not exist (#1048). push-rules.sh fails until
// the store reports every group of the commit, and names the ones it lacks.
func TestStagingHostFailsWhenTheStoreDoesNotServeARuleGroupItWasSent(t *testing.T) {
	for _, tool := range []string{"python3", "helm"} {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("CI") != "" {
				t.Fatalf("%s is not on PATH, and CI must render the store's rules", tool)
			}
			t.Skipf("%s is not on PATH", tool)
		}
	}
	bin, host := t.TempDir(), t.TempDir()
	sent := filepath.Join(bin, "sent.tar")
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(fmt.Sprintf("#!/usr/bin/env bash\ncat > %q\n", sent)), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"metrics-store-key", "metrics-store-known-hosts"} {
		if err := os.WriteFile(filepath.Join(host, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store := newLoadedStore(t, sent, "loop-runtime-cells")

	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/metrics-store/push-rules.sh"))
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "METRICS_STORE_KEY_DIR="+host,
		"METRICS_STORE_URL="+store.URL, "METRICS_STORE_CHECK_SECONDS=2")
	out, err := cmd.CombinedOutput()

	if err == nil {
		t.Fatalf("push-rules.sh exited 0 while the store lacked a group it was sent\n%s", out)
	}
	if !strings.Contains(string(out), "tenant-apps.yml: loop-runtime-cells: loop_runtime_cell:kube_state_metrics_sample:timestamp") {
		t.Errorf("the failure does not name the rules of the missing group:\n%s", out)
	}
}

// The capacity alerts of #1028 went into a group the store already had: checking groups
// alone would have passed. A rule the store lacks in a group it has fails the push too.
func TestStagingHostFailsWhenTheStoreDoesNotServeARuleOfAGroupItHas(t *testing.T) {
	for _, tool := range []string{"python3", "helm"} {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("CI") != "" {
				t.Fatalf("%s is not on PATH, and CI must render the store's rules", tool)
			}
			t.Skipf("%s is not on PATH", tool)
		}
	}
	bin, host := t.TempDir(), t.TempDir()
	sent := filepath.Join(bin, "sent.tar")
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(fmt.Sprintf("#!/usr/bin/env bash\ncat > %q\n", sent)), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"metrics-store-key", "metrics-store-known-hosts"} {
		if err := os.WriteFile(filepath.Join(host, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store := newLoadedStore(t, sent, "LoopRuntimeCellHeadroomLow")

	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/metrics-store/push-rules.sh"))
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "METRICS_STORE_KEY_DIR="+host,
		"METRICS_STORE_URL="+store.URL, "METRICS_STORE_CHECK_SECONDS=2")
	out, err := cmd.CombinedOutput()

	if err == nil {
		t.Fatalf("push-rules.sh exited 0 while the store lacked a rule it was sent\n%s", out)
	}
	if !strings.Contains(string(out), ": LoopRuntimeCellHeadroomLow") || !strings.Contains(string(out), "capacity.yml") {
		t.Errorf("the failure does not name the missing alert and its file:\n%s", out)
	}
}
