// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"strings"
	"testing"
)

// toolDownloads is the directory every CI step that runs install-tools.sh keeps its checked
// downloads in (INSTALL_TOOLS_DOWNLOADS), restored from and saved to the Actions cache.
const toolDownloads = "${{ runner.temp }}/tool-downloads"

// A job that downloads a pinned tool on every run fails with the release host: on run
// 52437839477 github.com answered 502 four times for yq, and the operator-kind job of #1880
// went red with nothing wrong in the change (#1883). Every step that runs install-tools.sh
// keeps its downloads in toolDownloads, restored before it from a cache keyed by the hash of
// the locks, so a job whose locks did not change installs without the network. The save comes
// after the install, under the same condition, and never from a merge group
// (TestNothingWritesTheActionsCacheFromAMergeGroup).
func TestEveryJobThatInstallsToolsKeepsTheirDownloadsInTheCache(t *testing.T) {
	var installs int
	for where, steps := range usesSteps(t) {
		for i, step := range steps {
			if !strings.Contains(step.Run, "install-tools.sh") {
				continue
			}
			installs++
			if got := step.Env["INSTALL_TOOLS_DOWNLOADS"]; got != toolDownloads {
				t.Errorf("%s, step %q: INSTALL_TOOLS_DOWNLOADS is %q, want %q", where, step.Name, got, toolDownloads)
			}
			restore := cacheStep(steps[:i], "actions/cache/restore@", true)
			if restore == nil {
				t.Errorf("%s, step %q: no actions/cache/restore of %s comes right before it", where, step.Name, toolDownloads)
			} else {
				key, _ := restore.With["key"].(string)
				if !strings.Contains(key, "hashFiles(") || !strings.Contains(key, "infra/tools/") {
					t.Errorf("%s, step %q: the restore's key %q is not the hash of the locks", where, restore.Name, key)
				}
				if restore.If != step.If {
					t.Errorf("%s, step %q: the restore runs on %q and the install on %q", where, restore.Name, restore.If, step.If)
				}
			}
			save := cacheStep(steps[i+1:], "actions/cache/save@", false)
			if save == nil {
				t.Errorf("%s, step %q: no actions/cache/save of %s comes right after it", where, step.Name, toolDownloads)
			} else if restore != nil && save.With["key"] != restore.With["key"] {
				t.Errorf("%s, step %q: the save's key %v is not the restore's %v", where, save.Name, save.With["key"], restore.With["key"])
			}
		}
	}
	if installs == 0 {
		t.Fatal("no step runs install-tools.sh: this test checks nothing")
	}
}

// cacheStep returns the step next to the install, the last of steps when before is true or the
// first otherwise, if it uses the given cache action on toolDownloads.
func cacheStep(steps []ciStep, uses string, before bool) *ciStep {
	if len(steps) == 0 {
		return nil
	}
	s := steps[0]
	if before {
		s = steps[len(steps)-1]
	}
	if !strings.HasPrefix(s.Uses, uses) || s.With["path"] != toolDownloads {
		return nil
	}
	return &s
}
