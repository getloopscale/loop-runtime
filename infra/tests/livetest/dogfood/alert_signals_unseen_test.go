// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"os/exec"
	"path/filepath"
	"sort"
	"testing"

	"github.com/getloopscale/loop-runtime/infra/tests/livetest/alertsignals"
)

// An excuse is keyed by the exact selector an alert reads. When a rule changes its selector,
// the old key excuses nothing and the new selector is reported absent on staging, a round
// later (#1945). Every key must be a selector some delivered alert reads now.
func TestEveryStagingExcuseNamesASelectorAnAlertReads(t *testing.T) {
	rulesDir := filepath.Join(t.TempDir(), "rules")
	if out, err := exec.Command("python3", "-I", "../../../staging/metrics-store/render_rules.py", rulesDir).CombinedOutput(); err != nil {
		t.Fatalf("render the rules: %v\n%s", err, out)
	}
	rules, err := alertsignals.Load(rulesDir)
	if err != nil {
		t.Fatal(err)
	}
	byAlert, err := alertsignals.Selectors(rules)
	if err != nil {
		t.Fatal(err)
	}
	read := map[string]bool{}
	for _, selectors := range byAlert {
		for _, s := range selectors {
			read[s] = true
		}
	}
	var stale []string
	for s := range unseenOnStaging {
		if !read[s] {
			stale = append(stale, s)
		}
	}
	sort.Strings(stale)
	if len(stale) > 0 {
		t.Errorf("unseenOnStaging excuses selectors no delivered alert reads:\n%v", stale)
	}
}
