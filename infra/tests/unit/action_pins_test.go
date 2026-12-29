// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// The comment beside an action pinned by commit is what a reviewer reads, and nothing
// checked it. A Dependabot bump moved actions/setup-go from v5.5.0 to v7.1.0 and left
// `# v5.5.0`; v6 exports GOTOOLCHAIN=local, and the merge queue failed on a change that
// read as a patch bump. .github/scripts/action_pins.py checks each comment against
// .github/action-pins.lock, offline, and verifies or rewrites the lock with git ls-remote.
// These tests run its check over this repository and its three commands over scratch trees.

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	pinSetupGo  = "d8cbb8045d7f43706b9177cceb36c1f91a6644d5"
	pinCheckout = "3d3c42e5aac5ba805825da76410c181273ba90b1"
	pinTagObj   = "1111111111111111111111111111111111111111"
)

func runActionPins(t *testing.T, root string, env []string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("python3", append([]string{"-I", filepath.Join(repoRoot(), ".github", "scripts", "action_pins.py")}, append(args, root)...)...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// pinTree writes a scratch repository with one workflow and, when lock is not empty, a lock.
func pinTree(t *testing.T, workflow, lock string) string {
	t.Helper()
	root := t.TempDir()
	write := func(rel, content string) {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".github/workflows/ci.yml", workflow)
	if lock != "" {
		write(".github/action-pins.lock", lock)
	}
	return root
}

func pinWorkflow(setupGoComment string) string {
	return "jobs:\n  a:\n    steps:\n" +
		"      - uses: actions/checkout@" + pinCheckout + " # v7.0.1\n" +
		"      - uses: actions/setup-go@" + pinSetupGo + " # " + setupGoComment + " (SHA-pin)\n" +
		"      - uses: ./.github/actions/local\n" +
		"      - uses: docker://alpine:3\n"
}

const pinLock = "# lock\n" +
	"actions/checkout\t" + pinCheckout + "\tv7.0.1\n" +
	"actions/setup-go\t" + pinSetupGo + "\tv7.1.0\n"

// fakeGit puts a `git` on PATH whose ls-remote prints the given lines.
func fakeGit(t *testing.T, lsRemote string) []string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ls-remote.txt"), []byte(lsRemote), 0o644); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n[ \"$1\" = ls-remote ] || exit 2\ncat '" + filepath.Join(dir, "ls-remote.txt") + "'\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH")}
}

func TestEveryPinnedActionCommentNamesTheTagOfItsCommit(t *testing.T) {
	if out, err := runActionPins(t, repoRoot(), nil, "check"); err != nil {
		t.Fatalf("a pinned action's comment does not name the tag of its commit:\n%s", out)
	}
}

func TestPinCheckAcceptsTheTagOfEachCommit(t *testing.T) {
	if out, err := runActionPins(t, pinTree(t, pinWorkflow("v7.1.0"), pinLock), nil, "check"); err != nil {
		t.Fatalf("the check refused pins whose comments name their tags:\n%s", out)
	}
}

func TestPinCheckRefusesACommentThatNamesAnotherTag(t *testing.T) {
	out, err := runActionPins(t, pinTree(t, pinWorkflow("v5.5.0"), pinLock), nil, "check")
	if err == nil || !strings.Contains(out, "the comment says v5.5.0, but actions/setup-go@"+pinSetupGo+" is v7.1.0") {
		t.Fatalf("the check accepted a comment naming another release: err=%v\n%s", err, out)
	}
}

func TestPinCheckRefusesAPinTheLockDoesNotHave(t *testing.T) {
	lock := "actions/checkout\t" + pinCheckout + "\tv7.0.1\n"
	out, err := runActionPins(t, pinTree(t, pinWorkflow("v7.1.0"), lock), nil, "check")
	if err == nil || !strings.Contains(out, "actions/setup-go@"+pinSetupGo+" is not in .github/action-pins.lock") {
		t.Fatalf("the check accepted a pin missing from the lock: err=%v\n%s", err, out)
	}
}

func TestPinCheckRefusesALockEntryNothingPins(t *testing.T) {
	lock := pinLock + "actions/cache\t55cc8345863c7cc4c66a329aec7e433d2d1c52a9\tv6.1.0\n"
	out, err := runActionPins(t, pinTree(t, pinWorkflow("v7.1.0"), lock), nil, "check")
	if err == nil || !strings.Contains(out, "actions/cache@55cc8345863c7cc4c66a329aec7e433d2d1c52a9 is pinned nowhere") {
		t.Fatalf("the check accepted a lock entry no workflow pins: err=%v\n%s", err, out)
	}
}

func TestPinUpdateRecordsTheMostSpecificTagOfEachCommit(t *testing.T) {
	// v7.1.0 is annotated: its own line carries the tag object, the peeled line the commit.
	// v7 moves with every v7 release; the lock wants the tag of one release.
	remote := pinTagObj + "\trefs/tags/v7.1.0\n" +
		pinSetupGo + "\trefs/tags/v7.1.0^{}\n" +
		pinSetupGo + "\trefs/tags/v7\n" +
		pinCheckout + "\trefs/tags/v7.0.1\n" +
		pinCheckout + "\trefs/tags/v7\n"
	root := pinTree(t, pinWorkflow("v7.1.0"), "")
	if out, err := runActionPins(t, root, fakeGit(t, remote), "update"); err != nil {
		t.Fatalf("update failed:\n%s", out)
	}
	lock, err := os.ReadFile(filepath.Join(root, ".github", "action-pins.lock"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"actions/setup-go\t" + pinSetupGo + "\tv7.1.0\n", "actions/checkout\t" + pinCheckout + "\tv7.0.1\n"} {
		if !strings.Contains(string(lock), want) {
			t.Errorf("the lock lacks %q:\n%s", want, lock)
		}
	}
}

func TestPinVerifyRefusesATagThatNoLongerPointsAtTheCommit(t *testing.T) {
	remote := "2222222222222222222222222222222222222222\trefs/tags/v7.1.0\n" +
		pinCheckout + "\trefs/tags/v7.0.1\n"
	out, err := runActionPins(t, pinTree(t, pinWorkflow("v7.1.0"), pinLock), fakeGit(t, remote), "verify")
	if err == nil || !strings.Contains(out, "tag v7.1.0 of actions/setup-go does not point at "+pinSetupGo) {
		t.Fatalf("verify accepted a tag that moved: err=%v\n%s", err, out)
	}
}
