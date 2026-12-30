// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The checks of the workflow run models that take a minute or more on a GitHub runner each
// have a job of their own. On pull request run 52764444163 runs-late took 271s (561s on run
// 52757599459), runs-commands 238s and runs-live-outside 138s, each near 70% of its step
// (#1977): runs-late-outputs 198s, runs-late 73s, runs-commands 142s,
// commands-without-ahead-rereported 67s, runs-live-creates-outside 87s and
// runs-live-outside-alone 50s.
func TestTheSlowestRunsChecksRunInDifferentGroups(t *testing.T) {
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "formal", "runs", "check.sh"), "quick")
	cmd.Env = append(os.Environ(), "FORMAL_LIST_GROUPS=true", "FORMAL_LIST_CHECKS=true")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("runs/check.sh quick with FORMAL_LIST_CHECKS=true: %v:\n%s", err, out)
	}
	groupOf := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			t.Fatalf("listing line %q is not \"<group> <config> <module>\"", line)
		}
		groupOf[fields[1]] = fields[0]
	}
	slow := []string{"runs-late-outputs", "runs-late", "runs-commands", "commands-without-ahead-rereported",
		"runs-live-creates-outside", "runs-live-outside-alone"}
	holder := map[string]string{}
	for _, config := range slow {
		group, ok := groupOf[config]
		if !ok {
			t.Fatalf("check %s is not in the quick profile of formal/runs", config)
		}
		if other, taken := holder[group]; taken {
			t.Errorf("group %s holds %s and %s", group, other, config)
		}
		holder[group] = config
	}
}
