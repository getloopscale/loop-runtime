// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The Actions cache holds 10 GB for the repository and evicts the least recently used entries
// past that, so an entry can vanish between the job that saves it and the job that restores it.
// On 2026-12-27 it held 12.7 GB, and the merge group of #1678 lost the envtest archive that its
// own envtest-cache job had saved 26 minutes earlier (run 52126713050). A cache only spares work,
// so a miss must never fail a job, and a merge group, whose branch no later run can read, must not
// fill it.

// usesSteps returns every step of the workflows and local actions, named by file and job.
func usesSteps(t *testing.T) map[string][]ciStep {
	t.Helper()
	steps := map[string][]ciStep{}
	workflows, err := filepath.Glob(filepath.Join(repoRoot(), ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range workflows {
		workflow := filepath.Base(file)
		for name, job := range ciJobs(t, workflow) {
			steps[workflow+" job "+name] = job.Steps
		}
	}
	actions, err := filepath.Glob(filepath.Join(repoRoot(), ".github", "actions", "*", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range actions {
		raw, err := os.ReadFile(file) //nolint:gosec // G304: a file of this repository
		if err != nil {
			t.Fatal(err)
		}
		var action struct {
			Runs struct {
				Steps []ciStep `yaml:"steps"`
			} `yaml:"runs"`
		}
		if err := yaml.Unmarshal(raw, &action); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		steps["action "+filepath.Base(filepath.Dir(file))] = action.Runs.Steps
	}
	if len(steps) == 0 {
		t.Fatal("no workflow or action found: this test checks nothing")
	}
	return steps
}

func TestNoJobFailsOnAnActionsCacheMiss(t *testing.T) {
	for where, steps := range usesSteps(t) {
		for _, step := range steps {
			if strings.HasPrefix(step.Uses, "actions/cache") && step.With["fail-on-cache-miss"] == true {
				t.Errorf("%s, step %q, fails on a cache miss: the cache can evict the entry at any time; hand a file to a later job of the run with actions/upload-artifact", where, step.Name)
			}
		}
	}
}

// The save step of a cache written from ci.yml, which runs on merge_group, starts with this
// condition. A merge group's branch is new for every entry of the queue and no other run reads
// its caches, so each one saved there is about 2 GB (the build, ops and infra Go caches) that
// only pushes out the entries develop's runs and the pull requests read.
const notOnAMergeGroup = "github.event_name != 'merge_group' && "

func TestNothingWritesTheActionsCacheFromAMergeGroup(t *testing.T) {
	var saves int
	for where, steps := range usesSteps(t) {
		for _, step := range steps {
			switch {
			case strings.HasPrefix(step.Uses, "actions/cache@"):
				t.Errorf("%s, step %q, uses actions/cache, which saves on every event: restore with actions/cache/restore and save with actions/cache/save under %q", where, step.Name, notOnAMergeGroup)
			case strings.HasPrefix(step.Uses, "actions/cache/save@"):
				saves++
				if !strings.HasPrefix(strings.Join(strings.Fields(step.If), " "), notOnAMergeGroup) {
					t.Errorf("%s, step %q, saves the cache with if %q, which does not start with %q", where, step.Name, step.If, notOnAMergeGroup)
				}
			}
		}
	}
	if saves == 0 {
		t.Error("no step saves the Actions cache: this test checked nothing")
	}
}
