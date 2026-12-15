// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package trufflehogscan

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The scan answers for the commit under test: all of its history, and no other branch's.
// CI fetches every branch, so a made-up URI on one unmerged branch once failed develop and
// every open pull request. The real scanner runs here, on a repository built for the test.
func TestScanCoversTheHistoryOfTheCommitUnderTestOnly(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commit := func(file, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, file), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", file)
		git("commit", "-q", "-m", "change "+file)
	}
	candidates := func() int {
		t.Helper()
		raw, err := execScanner{noVerification: true}.Scan(context.Background(), repo)
		if err != nil {
			t.Fatal(err)
		}
		findings, err := ParseFindings(strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		return len(findings)
	}

	git("init", "-q", "-b", "develop")
	commit("README", "nothing here\n")
	git("switch", "-q", "-c", "with-secret")
	commit("config.yaml", "uri: \"postgres"+"://admin:hunter2secret@db.internal:5432/app\"\n")
	commit("config.yaml", "uri: none\n") // out of the tree, still in the history
	planted := git("rev-parse", "HEAD")

	if candidates() == 0 {
		t.Error("a secret in the branch's own history was not found")
	}
	git("switch", "-q", "--detach", planted) // how actions/checkout leaves a pull request
	if candidates() == 0 {
		t.Error("a secret in the history of a detached commit was not found")
	}
	git("switch", "-q", "develop")
	if n := candidates(); n != 0 {
		t.Errorf("%d candidate(s) of another branch were charged to this commit", n)
	}
}
