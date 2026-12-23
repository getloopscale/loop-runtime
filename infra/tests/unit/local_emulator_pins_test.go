// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

type taskfileTaskVars struct {
	Vars  map[string]any `yaml:"vars"`
	Tasks map[string]struct {
		Vars map[string]any `yaml:"vars"`
	} `yaml:"tasks"`
}

func readTaskfileVars(t *testing.T, rel string) taskfileTaskVars {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(), rel))
	if err != nil {
		t.Fatal(err)
	}
	var file taskfileTaskVars
	if err := yaml.Unmarshal(raw, &file); err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	return file
}

// Local development runs the object store on the AWS emulator release staging runs, so
// a build that works locally works on staging. The two taskfiles each pin it; they must
// name the same release and binary.
func TestLocalEmulatorRunsTheReleaseStagingRuns(t *testing.T) {
	staging := readTaskfileVars(t, "taskfiles/staging.yml").Vars
	dev := readTaskfileVars(t, "taskfiles/dev.yml").Tasks
	for _, task := range []string{"emulator:install", "emulator:up"} {
		vars := dev[task].Vars
		if vars == nil {
			t.Fatalf("dev.yml has no vars for task %s", task)
		}
		for name, value := range vars {
			want, pinned := staging[name]
			if !pinned || (name != "EMULATOR_REPOSITORY" && name != "EMULATOR_VERSION" && name != "EMULATOR_SHA256") {
				continue
			}
			if value != want {
				t.Errorf("dev.yml %s %s = %v, staging.yml pins %v", task, name, value, want)
			}
		}
	}
	if dev["emulator:install"].Vars["EMULATOR_SHA256"] == nil {
		t.Error("dev.yml emulator:install pins no EMULATOR_SHA256")
	}
}
