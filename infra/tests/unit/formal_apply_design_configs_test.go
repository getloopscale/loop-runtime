// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The TLC configurations of ApplyDesign are what formal/delivery/apply_design_configs.py
// writes. A merge took configurations from both sides without running it: four added on
// develop lacked a guard constant the workspace had added, two of the workspace lacked
// develop's, and TLC refused them ("The constant parameter GRequeryOutcome is not assigned a
// value by the configuration file"). The generator runs here into a scratch directory and its
// output must be what the repository holds, file for file.
func TestTheApplyDesignConfigurationsAreWhatTheirGeneratorWrites(t *testing.T) {
	dir := filepath.Join(repoRoot(), "formal", "delivery")
	scratch := t.TempDir()
	script, err := os.ReadFile(filepath.Join(dir, "apply_design_configs.py")) //nolint:gosec // G304: a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "apply_design_configs.py"), script, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("python3", "-I", filepath.Join(scratch, "apply_design_configs.py")) //nolint:gosec // G204: the repository's generator
	cmd.Dir = scratch
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("apply_design_configs.py: %v\n%s", err, out)
	}

	generated := applyDesignFiles(t, scratch)
	committed := applyDesignFiles(t, dir)
	if len(generated) == 0 {
		t.Fatal("apply_design_configs.py wrote no configuration: this test checks nothing")
	}
	for _, name := range generated {
		want, err := os.ReadFile(filepath.Join(scratch, name)) //nolint:gosec // G304: the generator's output
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // G304: a file of this repository
		switch {
		case os.IsNotExist(err):
			t.Errorf("formal/delivery/%s is missing: run apply_design_configs.py and commit what it writes", name)
		case err != nil:
			t.Fatal(err)
		case !bytes.Equal(got, want):
			t.Errorf("formal/delivery/%s is not what apply_design_configs.py writes: run it and commit the result", name)
		}
	}
	for _, name := range committed {
		if _, err := os.Stat(filepath.Join(scratch, name)); os.IsNotExist(err) {
			t.Errorf("formal/delivery/%s is no longer written by apply_design_configs.py: remove it", name)
		}
	}
}

// applyDesignFiles lists the files of dir that apply_design_configs.py owns.
func applyDesignFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, "apply-design-") && (strings.HasSuffix(n, ".cfg") || n == "apply-design-checks.txt") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}
