// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The secret scan reads one commit's history, so a branch is covered only if a push to it
// scans it. ci.yml does that for the branches it names, and for the merge queue's branches on
// merge_group; secret-scan.yml has to take every other one, with no path filter.
func TestEveryBranchIsScannedForSecretsOnPush(t *testing.T) {
	type push struct {
		Branches       []string `yaml:"branches"`
		BranchesIgnore []string `yaml:"branches-ignore"`
		Paths          []string `yaml:"paths"`
		PathsIgnore    []string `yaml:"paths-ignore"`
	}
	read := func(name string) push {
		t.Helper()
		content, err := os.ReadFile(filepath.Join(repoRoot(), ".github", "workflows", name))
		if err != nil {
			t.Fatal(err)
		}
		var workflow struct {
			On struct {
				Push push `yaml:"push"`
			} `yaml:"on"`
		}
		if err := yaml.Unmarshal(content, &workflow); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return workflow.On.Push
	}
	ci, rest := read("ci.yml"), read("secret-scan.yml")
	content, err := os.ReadFile(filepath.Join(repoRoot(), ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var triggers struct {
		On map[string]any `yaml:"on"`
	}
	if err := yaml.Unmarshal(content, &triggers); err != nil {
		t.Fatal(err)
	}
	covered := slices.Clone(ci.Branches)
	if _, ok := triggers.On["merge_group"]; ok {
		covered = append(covered, "gh-readonly-queue/**")
	}
	if len(ci.Branches) == 0 || !slices.Equal(covered, rest.BranchesIgnore) {
		t.Errorf("ci.yml scans %v and secret-scan.yml leaves out %v: they must match", covered, rest.BranchesIgnore)
	}
	// The merge queue's commit is scanned by the secrets shard of ci.yml's go job, which a
	// merge group runs.
	secrets := false
	for _, entry := range ciJobs(t, "ci.yml")["go"].Steps {
		secrets = secrets || (entry.If == "matrix.shard == 'secrets'" && strings.Contains(entry.Run, "trufflehogscan"))
	}
	if !secrets {
		t.Error("ci.yml's go job has no secrets shard step running the trufflehog scan")
	}
	want := "github.event.pull_request.draft != true && (github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository)"
	if goIf := ciJobs(t, "ci.yml")["go"].If; goIf != want {
		t.Errorf("ci.yml's go job must run on every event but a draft or fork pull request, if %q", goIf)
	}
	if len(rest.Branches)+len(rest.Paths)+len(rest.PathsIgnore) != 0 {
		t.Errorf("secret-scan.yml filters its pushes further: %+v", rest)
	}
}

// secretScanCovered runs .github/scripts/secret_scan_covered.py against a fake pulls endpoint.
func secretScanCovered(t *testing.T, status int, pulls string) (map[string]string, string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/getloopscale/loop-runtime/pulls" || r.URL.Query().Get("head") != "getloopscale:feature" ||
			r.URL.Query().Get("state") != "open" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(pulls))
	}))
	defer server.Close()
	cmd := exec.Command("python3", filepath.Join(repoRoot(), ".github", "scripts", "secret_scan_covered.py"))
	cmd.Env = append(os.Environ(), "GITHUB_API_URL="+server.URL, "GITHUB_REPOSITORY=getloopscale/loop-runtime",
		"GITHUB_TOKEN=test", "BRANCH=feature")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("secret_scan_covered.py: %v\n%s", err, stderr.String())
	}
	outputs := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		k, v, _ := strings.Cut(line, "=")
		outputs[k] = v
	}
	return outputs, stderr.String()
}

// A push is left to ci.yml only when an open, ready pull request into develop or main has it
// as head: ci.yml's pull_request run scans it there. Every doubt scans here.
func TestSecretScanLeavesToCIOnlyAPushItsPullRequestScans(t *testing.T) {
	cases := []struct {
		name, pulls string
		status      int
		covered     string
	}{
		{"ready pull request into develop", `[{"number":7,"draft":false,"base":{"ref":"develop"}}]`, 200, "true"},
		{"ready pull request into main", `[{"number":7,"draft":false,"base":{"ref":"main"}}]`, 200, "true"},
		{"draft pull request into develop", `[{"number":7,"draft":true,"base":{"ref":"develop"}}]`, 200, "false"},
		{"stacked pull request", `[{"number":7,"draft":false,"base":{"ref":"other-branch"}}]`, 200, "false"},
		{"no pull request", `[]`, 200, "false"},
		{"API error", `{}`, 500, "false"},
		{"unexpected answer", `[{"number":7}]`, 200, "false"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, stderr := secretScanCovered(t, c.status, c.pulls)
			if out["covered"] != c.covered {
				t.Errorf("covered=%q, want %q\n%s", out["covered"], c.covered, stderr)
			}
			if c.covered == "true" && out["pull_request"] != "7" {
				t.Errorf("pull_request=%q, want 7", out["pull_request"])
			}
		})
	}
}

// Every step after the lookup runs only when the lookup did not find the push covered, and the
// lookup itself answers false on any doubt (above).
func TestSecretScanStepsRunUnlessCIScansThePush(t *testing.T) {
	job, ok := ciJobs(t, "secret-scan.yml")["scan"]
	if !ok {
		t.Fatal("secret-scan.yml has no scan job")
	}
	lookup := -1
	for i, step := range job.Steps {
		if step.ID == "covered" {
			lookup = i
			if !strings.Contains(step.Run, "secret_scan_covered.py") {
				t.Errorf("the covered step does not run secret_scan_covered.py: %q", step.Run)
			}
		}
	}
	if lookup < 0 {
		t.Fatal("secret-scan.yml has no step with id covered")
	}
	scans := false
	for _, step := range job.Steps[lookup+1:] {
		if step.If != "steps.covered.outputs.covered != 'true'" {
			t.Errorf("step %q runs whatever the lookup said: if %q", step.Name+step.Uses, step.If)
		}
		scans = scans || strings.Contains(step.Run, "trufflehogscan")
	}
	if !scans {
		t.Error("no step after the lookup runs the trufflehog scan")
	}
}
