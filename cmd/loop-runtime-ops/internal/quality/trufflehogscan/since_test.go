// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package trufflehogscan

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A pull request and a merge group scan the commits after their base; every commit of develop
// was scanned with the whole history on its push. A push never scans less than the whole
// history, whatever the environment says.
func TestTheScanScopeFollowsTheEvent(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for _, tc := range []struct {
		event, since string
		want         string
		wantErr      error
	}{
		{event: "push", since: "", want: ""},
		{event: "push", since: sha, wantErr: ErrWholeHistoryRequired},
		{event: "", since: "", want: ""},
		{event: "", since: sha, wantErr: ErrWholeHistoryRequired},
		{event: "workflow_dispatch", since: sha, wantErr: ErrWholeHistoryRequired},
		{event: "pull_request", since: sha, want: sha},
		{event: "merge_group", since: sha, want: sha},
		{event: "pull_request", since: "", wantErr: ErrBaseRequired},
		{event: "merge_group", since: "", wantErr: ErrBaseRequired},
		{event: "pull_request", since: "HEAD~1", wantErr: ErrBaseRequired},
	} {
		got, err := ScanSince(tc.event, tc.since)
		if !errors.Is(err, tc.wantErr) || got != tc.want {
			t.Errorf("ScanSince(%q, %q) = %q, %v; want %q, %v", tc.event, tc.since, got, err, tc.want, tc.wantErr)
		}
	}
}

// After the base, finding nothing is the usual answer: the base's history holds the
// baseline's candidates, and this pass does not walk it.
func TestAScanAfterTheBaseThatFindsNothingPasses(t *testing.T) {
	base := baseWith(t, found(t, line("Postgres", "a.md", pgURI(), false)))
	out, err := violationOf(Check(context.Background(), Config{
		BaselinePath: base, Scanner: stubScanner{out: ""}, SinceCommit: strings.Repeat("b", 40),
	}))
	if err != nil {
		t.Fatalf("a scan after the base with no candidate must pass; err=%v", err)
	}
	if !strings.Contains(out.Reason, "after "+strings.Repeat("b", 40)) {
		t.Errorf("the reason must say the pass covered only the commits after the base: %q", out.Reason)
	}
}

func TestAScanAfterTheBaseStillRefusesANewCandidate(t *testing.T) {
	base := baseWith(t, found(t, line("Postgres", "a.md", pgURI(), false)))
	_, err := violationOf(Check(context.Background(), Config{
		BaselinePath: base, SinceCommit: strings.Repeat("b", 40),
		Scanner: stubScanner{out: line("DigitalOceanToken", "infra/b.ts", fakeSecret(), false)},
	}))
	if !errors.Is(err, ErrUnadjudicated) {
		t.Fatalf("a new candidate after the base must fail; err=%v", err)
	}
}

// The real scanner on a repository built for the test: a secret committed after the base is
// found, one only before it is not this pass's, and a base the history does not reach, or
// reaches through a cut-off history, fails the scan instead of scanning less.
func TestTheScanAfterTheBaseCoversExactlyTheNewCommits(t *testing.T) {
	repo := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commit := func(file, content string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, file), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		git(repo, "add", file)
		git(repo, "commit", "-q", "-m", "change "+file)
		return git(repo, "rev-parse", "HEAD")
	}
	candidates := func(dir, since string) (int, error) {
		t.Helper()
		raw, err := execScanner{noVerification: true, since: since}.Scan(context.Background(), dir)
		if err != nil {
			return 0, err
		}
		findings, err := ParseFindings(strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		return len(findings), nil
	}

	git(repo, "init", "-q", "-b", "develop")
	commit("old.yaml", "uri: \"postgres"+"://admin:hunter2secret@db.internal:5432/app\"\n")
	base := commit("README", "nothing here\n")
	if n, err := candidates(repo, base); err != nil || n != 0 {
		t.Errorf("nothing was committed after the base, yet the pass found %d candidate(s) (err=%v)", n, err)
	}
	commit("new.yaml", "uri: \"postgres"+"://deploy:s3cr3tpassword@db.internal:5432/app\"\n")
	if n, err := candidates(repo, base); err != nil || n != 1 {
		t.Errorf("the secret committed after the base: %d candidate(s), want 1 (err=%v)", n, err)
	}

	// A base that is not an ancestor of HEAD names no range.
	git(repo, "switch", "-q", "-c", "elsewhere", base)
	other := commit("other", "x\n")
	git(repo, "switch", "-q", "develop")
	if _, err := candidates(repo, other); !errors.Is(err, ErrScanFailed) {
		t.Errorf("a base outside HEAD's history must fail the scan; err=%v", err)
	}

	// A history cut before the base: the range is not all there.
	shallow := filepath.Join(t.TempDir(), "shallow")
	git(repo, "clone", "-q", "--depth", "1", "--branch", "develop", "file://"+repo, shallow)
	if _, err := candidates(shallow, base); !errors.Is(err, ErrScanFailed) {
		t.Errorf("a base the shallow history does not hold must fail the scan; err=%v", err)
	}

	// A merge commit two deep, as a pull request's: its first parent, the base, is there, and
	// the branch's own commits stop at the shallow cut. The range is not all there either.
	git(repo, "switch", "-q", "-c", "feature", base)
	commit("f1", "1\n")
	commit("f2", "2\n")
	git(repo, "switch", "-q", "develop")
	tip := git(repo, "rev-parse", "HEAD")
	git(repo, "merge", "-q", "--no-ff", "-m", "merge", "feature")
	merged := filepath.Join(t.TempDir(), "merged")
	git(repo, "clone", "-q", "--depth", "2", "--branch", "develop", "file://"+repo, merged)
	if _, err := candidates(merged, tip); !errors.Is(err, ErrScanFailed) {
		t.Errorf("a range cut by the shallow history must fail the scan; err=%v", err)
	}
}
