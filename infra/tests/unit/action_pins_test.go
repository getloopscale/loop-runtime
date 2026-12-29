// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// The comment beside an action pinned by commit is what a reviewer reads, and nothing
// checked it. A bump moved actions/setup-go from v5.5.0 to v7.1.0 and left `# v5.5.0`;
// v6 exports GOTOOLCHAIN=local, and the merge queue failed on a change that read as a
// patch bump. .github/scripts/action_pins.py verify asks GitHub, with git ls-remote, which
// tags point at each pinned commit; ci.yml's public-checks runs it. These tests run it over
// scratch trees with a fake git, so they need no network.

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

// pinTree writes a scratch repository with one workflow.
func pinTree(t *testing.T, workflow string) string {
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
	return root
}

func pinWorkflow(setupGoComment string) string {
	return "jobs:\n  a:\n    steps:\n" +
		"      - uses: actions/checkout@" + pinCheckout + " # v7.0.1\n" +
		"      - uses: actions/setup-go@" + pinSetupGo + " # " + setupGoComment + "\n" +
		"      - uses: ./.github/actions/local\n" +
		"      - uses: docker://alpine:3\n"
}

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

// remoteTags is what GitHub answers for both actions: v7.1.0 is annotated, so its own line
// carries the tag object and the peeled line the commit; v7 moves with every v7 release.
const remoteTags = pinTagObj + "\trefs/tags/v7.1.0\n" +
	pinSetupGo + "\trefs/tags/v7.1.0^{}\n" +
	pinSetupGo + "\trefs/tags/v7\n" +
	pinCheckout + "\trefs/tags/v7.0.1\n" +
	pinCheckout + "\trefs/tags/v7\n"

func TestPinVerifyAcceptsTheReleaseTagOfEachCommit(t *testing.T) {
	if out, err := runActionPins(t, pinTree(t, pinWorkflow("v7.1.0")), fakeGit(t, remoteTags), "verify"); err != nil {
		t.Fatalf("verify refused pins whose comments name their release tags:\n%s", out)
	}
}

// A Dependabot bump rewrites the SHA and the comment and nothing else in the repository.
func TestPinVerifyAcceptsABumpThatChangedOnlyThePinLine(t *testing.T) {
	root := pinTree(t, pinWorkflow("v7.1.0"))
	if _, err := os.Stat(filepath.Join(root, ".github", "action-pins.lock")); err == nil {
		t.Fatal("the scratch tree has a lock; the case is a tree without one")
	}
	if out, err := runActionPins(t, root, fakeGit(t, remoteTags), "verify"); err != nil {
		t.Fatalf("verify refused a bump that changed only the pin line:\n%s", out)
	}
}

func TestPinVerifyRefusesACommentThatNamesAnotherRelease(t *testing.T) {
	out, err := runActionPins(t, pinTree(t, pinWorkflow("v5.5.0")), fakeGit(t, remoteTags), "verify")
	if err == nil || !strings.Contains(out, "the comment says v5.5.0, but actions/setup-go@"+pinSetupGo+" is v7.1.0") {
		t.Fatalf("verify accepted a comment naming another release: err=%v\n%s", err, out)
	}
}

func TestPinVerifyRefusesTheMovingMajorTag(t *testing.T) {
	out, err := runActionPins(t, pinTree(t, pinWorkflow("v7")), fakeGit(t, remoteTags), "verify")
	if err == nil || !strings.Contains(out, "the comment says v7, but actions/setup-go@"+pinSetupGo+" is v7.1.0") {
		t.Fatalf("verify accepted v7, which moves with the next release: err=%v\n%s", err, out)
	}
}

// Dependabot rewrote `# v7.0.0` to `# v7.0.1` and left `# v7.0.0 (SHA-pin; issue #233)` on
// the same bump of actions/checkout, so a comment with anything after its tag goes stale.
func TestPinVerifyRefusesTextAfterTheTag(t *testing.T) {
	out, err := runActionPins(t, pinTree(t, pinWorkflow("v7.1.0 (SHA-pin; issue #233)")), fakeGit(t, remoteTags), "verify")
	if err == nil || !strings.Contains(out, "write the comment as `# v7.1.0` alone") {
		t.Fatalf("verify accepted text after the tag, which Dependabot does not rewrite: err=%v\n%s", err, out)
	}
}

func TestPinVerifyRefusesACommitNoReleaseTagNames(t *testing.T) {
	remote := pinCheckout + "\trefs/tags/v7.0.1\n"
	out, err := runActionPins(t, pinTree(t, pinWorkflow("v7.1.0")), fakeGit(t, remote), "verify")
	if err == nil || !strings.Contains(out, "no version tag of actions/setup-go points at "+pinSetupGo) {
		t.Fatalf("verify accepted a commit no tag names, or a tag rewritten upstream: err=%v\n%s", err, out)
	}
}

// The check runs where a bump has to pass it: in public-checks, which CI gate requires on
// every pull request and merge group, with no condition that could skip it.
func TestPublicChecksVerifiesEveryActionPin(t *testing.T) {
	job, ok := ciJobs(t, "ci.yml")["public-checks"]
	if !ok {
		t.Fatal("ci.yml has no public-checks job")
	}
	for _, step := range job.Steps {
		if strings.Contains(step.Run, ".github/scripts/action_pins.py verify") {
			if step.If != "" {
				t.Errorf("the pin check runs only if %q", step.If)
			}
			return
		}
	}
	t.Fatal("public-checks does not run action_pins.py verify")
}
