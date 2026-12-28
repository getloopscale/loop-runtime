// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os/exec"
	"sort"
	"strings"
	"testing"
)

// approvedTestFileDeletions lists the *_test.go files this branch may delete, each with the
// approval that covers it. Any other test file deleted against develop fails
// TestNoTestFileDeletedWithoutDeclaration and has to be restored (#1429).
var approvedTestFileDeletions = map[string]string{
	// It ran infra/tests/livetest/dogfood/preflight.sh, which #1429 deletes; the owner
	// approved deleting both together.
	"infra/tests/unit/dogfood_preflight_test.go": "#1429, owner",
}

// branchDeletedTestFiles returns the *_test.go files deleted between the merge base with
// origin/develop and HEAD. It skips when there is no such base (a shallow clone, or HEAD on
// develop itself).
func branchDeletedTestFiles(t *testing.T) []string {
	t.Helper()
	root := repoRoot()
	git := func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	base, err := git("merge-base", "HEAD", "origin/develop")
	if err != nil || base == "" {
		t.Skip("no merge base with origin/develop")
	}
	if head, _ := git("rev-parse", "HEAD"); head == base {
		t.Skip("HEAD is the merge base with origin/develop")
	}
	out, err := git("diff", "--no-renames", "--diff-filter=D", "--name-only", base, "HEAD")
	if err != nil {
		t.Fatalf("git diff: %v", err)
	}
	var deleted []string
	for _, f := range strings.Split(out, "\n") {
		if strings.HasSuffix(f, "_test.go") {
			deleted = append(deleted, f)
		}
	}
	sort.Strings(deleted)
	return deleted
}

func TestNoTestFileDeletedWithoutDeclaration(t *testing.T) {
	for _, f := range branchDeletedTestFiles(t) {
		if _, ok := approvedTestFileDeletions[f]; !ok {
			t.Errorf("%s is deleted on this branch but no approved deletion names it: restore it from develop", f)
		}
	}
}
