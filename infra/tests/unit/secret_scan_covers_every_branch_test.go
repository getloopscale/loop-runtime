// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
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
	if goIf := ciJobs(t, "ci.yml")["go"].If; !strings.HasPrefix(strings.TrimSpace(goIf), "github.event_name != 'pull_request' ||") {
		t.Errorf("ci.yml's go job must run on every event but a fork pull request, if %q", goIf)
	}
	if len(rest.Branches)+len(rest.Paths)+len(rest.PathsIgnore) != 0 {
		t.Errorf("secret-scan.yml filters its pushes further: %+v", rest)
	}
}
