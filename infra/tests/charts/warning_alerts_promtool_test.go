// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// These warnings read a metric nothing exported, or a limit their histogram could not
// reach, so none of them could fire (#556).
func TestRewrittenWarningsFireUnderPromtool(t *testing.T) {
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("promtool is not on PATH, and CI must test the alerts")
		}
		t.Skip("promtool is not on PATH (https://prometheus.io/download)")
	}
	work := t.TempDir()
	renderStoreRules(t, work)
	files, err := filepath.Glob("testdata/warning_alerts/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no promtool cases (%v)", err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Base(f)
		if err := os.WriteFile(filepath.Join(work, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Run(strings.TrimSuffix(name, ".yaml"), func(t *testing.T) {
			cmd := exec.Command(promtool, "test", "rules", name)
			cmd.Dir = work
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("promtool test rules %s: %v\n%s", name, err, out)
			}
		})
	}
}
