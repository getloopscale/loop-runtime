// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A staging unit that sets its own PATH replaces systemd's default, and the scripts it runs
// call host tools that live in the sbin directories: db-entry.sh loads nftables with nft
// (/usr/sbin on Ubuntu). Without them the nightly rebuild stopped at its last step with
// "nft: command not found" (getloopscale/loop-runtime#271).
func TestStagingUnitsKeepTheSbinDirectoriesInTheirPath(t *testing.T) {
	units, err := filepath.Glob(filepath.Join(repoRoot(), "infra", "staging", "systemd", "*.service"))
	if err != nil || len(units) == 0 {
		t.Fatalf("no staging units found: %v", err)
	}
	checked := 0
	for _, unit := range units {
		body, err := os.ReadFile(unit)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(body), "\n") {
			value, ok := strings.CutPrefix(strings.TrimSpace(line), "Environment=PATH=")
			if !ok {
				continue
			}
			checked++
			dirs := strings.Split(strings.Trim(value, `"`), ":")
			for _, want := range []string{"/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin"} {
				if !contains(dirs, want) {
					t.Errorf("%s sets PATH=%s, which drops %s from systemd's default", filepath.Base(unit), value, want)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no staging unit sets PATH; the test reads nothing")
	}
}
