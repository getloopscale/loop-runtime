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

// On a self-hosted runner the host keeps what a job leaves. The emulator starts its RDS
// databases as Docker containers on the host, labelled aws-emulator.service, under fixed
// names: one left behind makes the next run fail on a name in use. The cleanup step that
// always runs removes them with the kind cluster.
func TestAWSEmulatorE2ERemovesTheEmulatorContainersItLeavesOnTheHost(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(), ".github", "workflows", "aws-emulator-e2e.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string `yaml:"name"`
				If   string `yaml:"if"`
				Run  string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatal(err)
	}
	for _, job := range wf.Jobs {
		for _, step := range job.Steps {
			if step.If == "${{ always() }}" && strings.Contains(step.Run, "docker rm -f") && strings.Contains(step.Run, "label=aws-emulator.service") {
				return
			}
		}
	}
	t.Error("no step that always runs removes the containers labelled aws-emulator.service")
}
