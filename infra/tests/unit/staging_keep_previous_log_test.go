// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// The deploy and the validation of a commit write $STATE_DIR/logs/<sha>.log and
// <sha>.validate.log, and the next round of the same commit, after the 06:00 rebuild,
// truncated them: the deploys of b6f0221 at 00:58 and of 3e93b7a at 01:48 left no log to read
// on 2026-12-31. infra/staging/keep-previous-log.sh moves a log aside, under the time it was
// last written, before a round writes its own.

func keepPreviousLog(t *testing.T, file string) {
	t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "staging", "keep-previous-log.sh"), file)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("keep-previous-log.sh %s: %v\n%s", file, err, out)
	}
}

func logNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func TestKeepPreviousLogMovesALogAsideUnderTheTimeItWasWritten(t *testing.T) {
	dir := t.TempDir()
	sha := strings.Repeat("ab", 20)
	for name, written := range map[string]time.Time{
		sha + ".log":          time.Date(2026, 12, 31, 0, 58, 2, 0, time.UTC),
		sha + ".validate.log": time.Date(2026, 12, 31, 1, 46, 9, 0, time.UTC),
	} {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, []byte("the round of 00:58\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, written, written); err != nil {
			t.Fatal(err)
		}
		keepPreviousLog(t, file)
	}
	want := []string{sha + ".20261231T005802Z.log", sha + ".validate.20261231T014609Z.log"}
	if got := logNames(t, dir); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("the logs of the earlier round are %v, want %v", got, want)
	}
	info, err := os.Stat(filepath.Join(dir, want[0]))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("the kept log is mode %v, want 0600: it holds the output of the bring-up (#633)", info.Mode().Perm())
	}
}

func TestKeepPreviousLogLeavesNothingWhenThereIsNoEarlierRound(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "cafe.log")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	keepPreviousLog(t, filepath.Join(dir, "absent.log"))
	keepPreviousLog(t, empty)
	if got := logNames(t, dir); strings.Join(got, " ") != "cafe.log" {
		t.Fatalf("a missing or empty log must be left as it is, got %v", got)
	}
}

func TestKeepPreviousLogKeepsTwoRoundsOfTheSameSecond(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "beef.log")
	written := time.Date(2026, 12, 31, 6, 40, 25, 0, time.UTC)
	for round := 0; round < 2; round++ {
		if err := os.WriteFile(file, []byte("a round\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, written, written); err != nil {
			t.Fatal(err)
		}
		keepPreviousLog(t, file)
	}
	if got := logNames(t, dir); len(got) != 2 {
		t.Fatalf("two rounds written in the same second must both be kept, got %v", got)
	}
}

// The validation keeps the earlier round's log in the same block of lines that creates its own,
// before it.
func TestStagingValidationKeepsTheEarlierRoundsLog(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "infra/validate/validate.sh"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	at := strings.Index(text, `: >"$log_file"`)
	if at < 0 {
		t.Fatal("infra/validate/validate.sh no longer truncates $log_file: the pattern is stale")
	}
	block := text[strings.LastIndex(text[:at], "\n\n")+1 : at]
	if !strings.Contains(block, "keep-previous-log.sh") {
		t.Error("infra/validate/validate.sh creates its log without keep-previous-log.sh moving the earlier round's aside first")
	}
}

func TestStagingDeployKeepsTheLogOfAnEarlierRoundOfTheSameCommit(t *testing.T) {
	h := newDeployHarness(t)
	sha := h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	logs := filepath.Join(h.state, "logs")
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	earlier := filepath.Join(logs, sha+".log")
	if err := os.WriteFile(earlier, []byte("the round of 00:58\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	written := time.Date(2026, 12, 31, 0, 58, 2, 0, time.UTC)
	if err := os.Chtimes(earlier, written, written); err != nil {
		t.Fatal(err)
	}

	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}

	kept, err := os.ReadFile(filepath.Join(logs, sha+".20261231T005802Z.log"))
	if err != nil || string(kept) != "the round of 00:58\n" {
		t.Fatalf("the earlier round's log was not kept (%v): %q; logs: %v", err, kept, logNames(t, logs))
	}
	if current, err := os.ReadFile(earlier); err != nil || strings.Contains(string(current), "00:58") {
		t.Errorf("this round's log is missing or still holds the earlier one (%v):\n%s", err, current)
	}
}
