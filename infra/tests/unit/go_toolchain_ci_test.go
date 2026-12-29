// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// Every CI job installs the Go that go.work names in its toolchain line. A module's go line
// is the oldest Go that module accepts, and the modules disagree: api asks for 1.26.12, the
// others for 1.26.1. A job that installed from cmd/loop-runtime-ops/go.mod got 1.26.1, and
// once setup-go v6 began exporting GOTOOLCHAIN=local, Go no longer fetched the newer
// toolchain on its own, so api stopped building in public-checks. go.work's toolchain is
// at least every module's go line, or the workspace does not load.

package unit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestEveryGoInstallInCIReadsTheWorkspaceToolchain(t *testing.T) {
	root := repoRoot()
	files, _ := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.y*ml"))
	actions, _ := filepath.Glob(filepath.Join(root, ".github", "actions", "*", "action.y*ml"))
	files = append(files, actions...)
	if len(files) == 0 {
		t.Fatal("no workflow or action found under .github")
	}
	installs := 0
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Jobs map[string]struct {
				Steps []ciStep `yaml:"steps"`
			} `yaml:"jobs"`
			Runs struct {
				Steps []ciStep `yaml:"steps"`
			} `yaml:"runs"`
		}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			t.Fatalf("%s is not valid YAML: %v", file, err)
		}
		steps := doc.Runs.Steps
		for _, job := range doc.Jobs {
			steps = append(steps, job.Steps...)
		}
		rel, _ := filepath.Rel(root, file)
		for _, step := range steps {
			switch {
			case strings.HasPrefix(step.Uses, "actions/setup-go@"):
				installs++
				if v, ok := step.With["go-version"]; ok {
					t.Errorf("%s installs Go %v by hand instead of go.work's toolchain", rel, v)
				}
				f, _ := step.With["go-version-file"].(string)
				if f != "go.work" && !strings.HasSuffix(f, "/go.work") {
					t.Errorf("%s installs the Go of %q instead of go.work's toolchain", rel, f)
				}
			case strings.HasSuffix(step.Uses, "/setup-go-cached"):
				if f, ok := step.With["go-version-file"]; ok {
					t.Errorf("%s asks setup-go-cached for the Go of %v; it installs go.work's toolchain", rel, f)
				}
			}
		}
	}
	if installs == 0 {
		t.Fatal("no actions/setup-go step found: the test reads the wrong files")
	}
}
