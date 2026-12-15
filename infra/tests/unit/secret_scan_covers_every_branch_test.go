// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

// The secret scan reads one commit's history, so a branch is covered only if a push to it
// scans it. ci.yml does that for the branches it names; secret-scan.yml has to take every
// other one, with no path filter.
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
	if len(ci.Branches) == 0 || !slices.Equal(ci.Branches, rest.BranchesIgnore) {
		t.Errorf("ci.yml runs on a push to %v and secret-scan.yml leaves out %v: they must match", ci.Branches, rest.BranchesIgnore)
	}
	if len(rest.Branches)+len(rest.Paths)+len(rest.PathsIgnore) != 0 {
		t.Errorf("secret-scan.yml filters its pushes further: %+v", rest)
	}
}
