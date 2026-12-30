// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// A branch deletes a test file only when the owner approved it (#1429). Review rounds kept
// finding test files deleted without a word; this test names the approved deletions and fails
// on any other *_test.go file the branch deletes since it left origin/develop, committed or not.

package unit

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// approvedTestFileDeletions lists the test files the owner approved for deletion on this
// branch, by path from the repository root.
var approvedTestFileDeletions = []string{
	// The unit test of infra/tests/livetest/dogfood/preflight.sh, which nothing ran and which
	// checked a namespace no deploy creates (#1429).
	"infra/tests/unit/dogfood_preflight_test.go",
	// The render test of the loop-runtime-platform umbrella chart, which ef0ea5cc8 removed, so
	// it tested a chart that no longer exists (#1516).
	"infra/tests/helm/loop-runtime-platform/defaults_test.go",
	// The lifecycle stand-in of the release sequence tests, which took the retirement production
	// now takes (releaseprop.TestLifecycleStandInLeavesWithTheRealLifecycle asks for its removal) (#1719).
	"operators/internal/kindtest/release_sequence_lifecycle_test.go",
}

func TestNoTestFileDeletedWithoutDeclaration(t *testing.T) {
	root := repoRoot()
	if exec.Command("git", "-C", root, "rev-parse", "--verify", "--quiet", "origin/develop^{commit}").Run() != nil {
		t.Skip("origin/develop is not fetched; there is no base to compare the branch with")
	}
	base, err := exec.Command("git", "-C", root, "merge-base", "HEAD", "origin/develop").Output()
	if err != nil {
		t.Fatalf("git merge-base HEAD origin/develop: %v", err)
	}
	// Against the working tree, so a deletion not yet committed counts too. A rename shows as a
	// deletion: the file under its old path is gone.
	out, err := exec.Command("git", "-C", root, "diff", "--name-only", "--no-renames", "--diff-filter=D",
		strings.TrimSpace(string(base)), "--", "*_test.go").Output()
	if err != nil {
		t.Fatalf("git diff: %v", err)
	}
	for _, path := range strings.Fields(string(out)) {
		if !slices.Contains(approvedTestFileDeletions, path) {
			t.Errorf("%s is deleted on this branch, but no approval names it; restore it or have the deletion approved and add it to approvedTestFileDeletions", path)
		}
	}
}
