// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// The workflows also run on the company forge, whose runner image has no GitHub CLI and whose
// job token the GitHub API does not accept. A step that calls `gh` passes on GitHub Actions and
// fails on the forge with "gh: command not found" (#340). Public release assets are fetched
// with curl instead.

package unit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// ghCommand matches `gh` used as a command: at the start of a line or after a shell operator.
var ghCommand = regexp.MustCompile(`(^|[;&|(]\s*|\$\(\s*)gh\s`)

func TestWorkflowStepsDoNotCallTheGitHubCLI(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(repoRoot(), ".github", "workflows", "*.y*ml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflow found under .github/workflows: %v", err)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var wf struct {
			Jobs map[string]struct {
				Steps []struct {
					Name string `yaml:"name"`
					Run  string `yaml:"run"`
				} `yaml:"steps"`
			} `yaml:"jobs"`
		}
		if err := yaml.Unmarshal(data, &wf); err != nil {
			t.Fatalf("%s is not valid YAML: %v", file, err)
		}
		for jobName, job := range wf.Jobs {
			for _, step := range job.Steps {
				for _, line := range strings.Split(step.Run, "\n") {
					code := strings.TrimSpace(line)
					if strings.HasPrefix(code, "#") {
						continue
					}
					if ghCommand.MatchString(code) {
						t.Errorf("%s, job %s, step %q calls the GitHub CLI, which the forge runner lacks: %s",
							filepath.Base(file), jobName, step.Name, code)
					}
				}
			}
		}
	}
}
