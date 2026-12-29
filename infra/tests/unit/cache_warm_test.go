// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A merge group reads the caches of its own ref and of main, never develop's: run 52460858388
// missed every Go and envtest entry develop had saved for days (#1883). cache-warm.yml saves
// them on main's ref. These tests hold its entries to what the ci.yml jobs restore: a key, a
// path or a scope that drifts is a silent miss, never a failure.

type warmJob struct {
	If       string            `yaml:"if"`
	Env      map[string]string `yaml:"env"`
	Steps    []ciStep          `yaml:"steps"`
	Strategy struct {
		Matrix map[string]any `yaml:"matrix"`
	} `yaml:"strategy"`
}

func warmJobs(t *testing.T, workflow string) map[string]warmJob {
	t.Helper()
	var wf struct {
		Jobs map[string]warmJob `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, ".github", "workflows", workflow)), &wf); err != nil {
		t.Fatalf("%s: %v", workflow, err)
	}
	return wf.Jobs
}

func warmStep(t *testing.T, where string, steps []ciStep, id string) ciStep {
	t.Helper()
	for _, s := range steps {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("%s has no step %q", where, id)
	return ciStep{}
}

func saveSteps(steps []ciStep) []ciStep {
	var saves []ciStep
	for _, s := range steps {
		if strings.HasPrefix(s.Uses, "actions/cache/save@") {
			saves = append(saves, s)
		}
	}
	return saves
}

// runOutputs runs a step's script with GITHUB_OUTPUT set and returns what it wrote there.
func runOutputs(t *testing.T, where, dir string, step ciStep, env map[string]string) map[string]string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "output")
	cmd := exec.Command("bash", "-c", step.Run) //nolint:gosec // G204: a script of this repository's workflows
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GITHUB_OUTPUT="+out)
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", where, err, b)
	}
	data, err := os.ReadFile(out) //nolint:gosec // G304: the file the step wrote
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			got[k] = v
		}
	}
	return got
}

func TestTheCacheWarmerSavesTheEnvtestArchiveCIRestores(t *testing.T) {
	ci := warmJobs(t, "ci.yml")["envtest-cache"]
	warm := warmJobs(t, "cache-warm.yml")["envtest"]
	ciPins := runOutputs(t, "ci.yml envtest-cache pins", repoRoot(), warmStep(t, "ci.yml envtest-cache", ci.Steps, "pins"), ci.Env)
	warmPins := runOutputs(t, "cache-warm.yml envtest pins", repoRoot(), warmStep(t, "cache-warm.yml envtest", warm.Steps, "pins"), nil)
	if ciPins["key"] == "" || warmPins["key"] != ciPins["key"] {
		t.Errorf("cache-warm.yml saves the envtest archive under %q, ci.yml's envtest-cache restores %q", warmPins["key"], ciPins["key"])
	}
	ciRestore := warmStep(t, "ci.yml envtest-cache", ci.Steps, "cache")
	warmSaves := saveSteps(warm.Steps)
	if len(warmSaves) != 1 || warmSaves[0].With["path"] != ciRestore.With["path"] {
		t.Errorf("cache-warm.yml's envtest job saves %v, want one save of ci.yml's path %v", warmSaves, ciRestore.With["path"])
	}
}

func TestTheCacheWarmerSavesTheToolDownloadsUnderTheSharedKey(t *testing.T) {
	saves := saveSteps(warmJobs(t, "cache-warm.yml")["tool-downloads"].Steps)
	if len(saves) != 1 || saves[0].With["path"] != toolDownloads || saves[0].With["key"] != toolDownloadsKey {
		t.Errorf("cache-warm.yml's tool-downloads job saves %v, want one save of %s under %s", saves, toolDownloads, toolDownloadsKey)
	}
}

// ciGoScopes returns the Go cache scopes some ci.yml job saves, and the paths of those saves.
func ciGoScopes(t *testing.T) (map[string]bool, map[string]bool) {
	t.Helper()
	scopes, paths := map[string]bool{}, map[string]bool{}
	for name, job := range warmJobs(t, "ci.yml") {
		var scope string
		for _, s := range job.Steps {
			switch {
			case strings.HasSuffix(s.Uses, "/private-go-workspace"):
				scope, _ = s.With["cache-scope"].(string)
			case strings.HasSuffix(s.Uses, "/setup-go-cached"):
				scope, _ = s.With["scope"].(string)
			}
		}
		saves := 0
		for _, s := range saveSteps(job.Steps) {
			if p, _ := s.With["path"].(string); strings.Contains(p, "go-build") {
				saves++
				paths[p] = true
			}
		}
		if saves == 0 || scope == "" {
			continue
		}
		if scope != "${{ matrix.cache-scope }}" {
			scopes[scope] = true
			continue
		}
		include, _ := job.Strategy.Matrix["include"].([]any)
		for _, entry := range include {
			e, _ := entry.(map[string]any)
			if save, _ := e["cache-save"].(bool); save {
				s, _ := e["cache-scope"].(string)
				scopes[s] = true
			}
		}
		if len(include) == 0 {
			t.Fatalf("ci.yml job %s saves the Go cache of a matrix scope and has no matrix include", name)
		}
	}
	if len(scopes) == 0 {
		t.Fatal("no ci.yml job saves a Go cache: this test checks nothing")
	}
	return scopes, paths
}

func TestTheCacheWarmerSavesEveryGoScopeCISaves(t *testing.T) {
	want, ciPaths := ciGoScopes(t)
	job := warmJobs(t, "cache-warm.yml")["go"]
	var got []string
	list, _ := job.Strategy.Matrix["scope"].([]any)
	for _, s := range list {
		name, _ := s.(string)
		got = append(got, name)
	}
	var wantList []string
	for s := range want {
		wantList = append(wantList, s)
	}
	sort.Strings(got)
	sort.Strings(wantList)
	if !slices.Equal(got, wantList) {
		t.Errorf("cache-warm.yml warms the Go scopes %v, ci.yml saves %v", got, wantList)
	}
	// The key comes from the action ci.yml restores with, in lookup-only mode.
	actions := 0
	for _, s := range job.Steps {
		switch {
		case strings.HasSuffix(s.Uses, "/private-go-workspace"):
			actions++
			if s.With["cache-scope"] != "${{ matrix.scope }}" || s.With["cache-lookup-only"] != "true" {
				t.Errorf("cache-warm.yml step %q: cache-scope %v and cache-lookup-only %v, want the matrix scope and true", s.ID, s.With["cache-scope"], s.With["cache-lookup-only"])
			}
		case strings.HasSuffix(s.Uses, "/setup-go-cached"):
			actions++
			if s.With["lookup-only"] != "true" {
				t.Errorf("cache-warm.yml step %q looks the Go key up with lookup-only %v, want true", s.ID, s.With["lookup-only"])
			}
		}
	}
	if actions != 2 {
		t.Errorf("cache-warm.yml's go job computes its key through %d Go cache actions, want private-go-workspace and setup-go-cached", actions)
	}
	saves := saveSteps(job.Steps)
	if len(saves) != 1 {
		t.Fatalf("cache-warm.yml's go job has %d saves, want 1", len(saves))
	}
	if p, _ := saves[0].With["path"].(string); !ciPaths[p] || len(ciPaths) != 1 {
		t.Errorf("cache-warm.yml saves the Go cache at %q, ci.yml at %v", p, ciPaths)
	}
}

// Every job checks out develop, the branch whose caches it saves, and drops a workflow_run that
// is not a push of this repository.
func TestTheCacheWarmerOnlyChecksOutDevelop(t *testing.T) {
	jobs := warmJobs(t, "cache-warm.yml")
	if len(jobs) == 0 {
		t.Fatal("cache-warm.yml has no job: this test checks nothing")
	}
	for name, job := range jobs {
		if !strings.Contains(job.If, "github.event.workflow_run.event == 'push'") || !strings.Contains(job.If, "github.event.workflow_run.head_repository.full_name == github.repository") {
			t.Errorf("cache-warm.yml job %s runs on a workflow_run that is not a push of this repository: if %q", name, job.If)
		}
		checkouts := 0
		for _, s := range job.Steps {
			if strings.HasPrefix(s.Uses, "actions/checkout@") {
				checkouts++
				if s.With["ref"] != "develop" {
					t.Errorf("cache-warm.yml job %s checks out %v, want develop", name, s.With["ref"])
				}
			}
		}
		if checkouts == 0 {
			t.Errorf("cache-warm.yml job %s checks nothing out", name)
		}
	}
}
