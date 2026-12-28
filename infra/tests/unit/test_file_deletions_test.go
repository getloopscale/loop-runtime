// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"errors"
	"fmt"
	"os"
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
	// approved deleting both together (answers to questions 21 and 22 on #1429).
	"infra/tests/unit/dogfood_preflight_test.go": "#1429, owner, questions 21 and 22",
}

// deletionBase returns the merge base of HEAD with origin/develop, using git to run git.
// Without one (a shallow clone, or no origin/develop) it returns an error when ci is set, so
// CI cannot pass the check by checking nothing, and "" (skip) otherwise. It also returns ""
// when HEAD is the merge base: there is nothing on the branch to check.
func deletionBase(git func(...string) (string, error), ci string) (string, error) {
	base, err := git("merge-base", "HEAD", "origin/develop")
	if err != nil || base == "" {
		if ci != "" {
			return "", fmt.Errorf("no merge base of HEAD with origin/develop (fetch it with full history): %v", err)
		}
		return "", nil
	}
	head, err := git("rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("git rev-parse HEAD: %v", err)
	}
	if head == base {
		return "", nil
	}
	return base, nil
}

// branchDeletedTestFiles returns the *_test.go files deleted between the merge base with
// origin/develop and HEAD. See deletionBase for when it skips.
func branchDeletedTestFiles(t *testing.T) []string {
	t.Helper()
	root := repoRoot()
	git := func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	base, err := deletionBase(git, os.Getenv("CI"))
	if err != nil {
		t.Fatal(err)
	}
	if base == "" {
		t.Skip("no merge base with origin/develop, or HEAD is that base")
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

func TestDeletionBaseFailsInCIWithoutAMergeBase(t *testing.T) {
	noBase := func(...string) (string, error) { return "", errors.New("no merge base") }
	if _, err := deletionBase(noBase, "true"); err == nil {
		t.Error("in CI, a missing merge base with origin/develop must be an error, not a skip")
	}
	if base, err := deletionBase(noBase, ""); err != nil || base != "" {
		t.Errorf("outside CI, a missing merge base = (%q, %v), want a skip (\"\", nil)", base, err)
	}
}
