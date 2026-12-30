// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Each job of formal.yml that checks a group of TLA+ models writes a proof once its script
// passed, and the job "TLC (quick)" runs formal/passed-groups.sh over those proofs. A proof
// counts only when it names the group's script, the profile quick and the commit the run
// checked out: a proof of the deep profile, of another commit or of no commit at all is
// refused, and so is a commit given to the script that is not a full SHA.

type formalGroup struct {
	Group  string `yaml:"group"`
	Script string `yaml:"script"`
	// Also names the groups the same job checks after Group, with the same script.
	Also string `yaml:"also"`
}

// formalMatrix returns the groups formal.yml runs, each with its script: one entry per group,
// a group of an entry's also included.
func formalMatrix(t *testing.T) []formalGroup {
	t.Helper()
	var wf struct {
		Jobs map[string]struct {
			Strategy struct {
				Matrix struct {
					Include []formalGroup `yaml:"include"`
				} `yaml:"matrix"`
			} `yaml:"strategy"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, ".github", "workflows", "formal.yml")), &wf); err != nil {
		t.Fatalf("formal.yml: %v", err)
	}
	entries := wf.Jobs["group"].Strategy.Matrix.Include
	if len(entries) == 0 {
		t.Fatal("formal.yml's group job lists no group")
	}
	var groups []formalGroup
	for _, e := range entries {
		groups = append(groups, formalGroup{Group: e.Group, Script: e.Script})
		for _, also := range strings.Fields(e.Also) {
			groups = append(groups, formalGroup{Group: also, Script: e.Script})
		}
	}
	return groups
}

// formalStep returns the step of formal.yml's job with the given name.
func formalStep(t *testing.T, job, name string) ciStep {
	t.Helper()
	for _, step := range ciJobs(t, "formal.yml")[job].Steps {
		if step.Name == name {
			return step
		}
	}
	t.Fatalf("formal.yml's %s job has no step %q", job, name)
	return ciStep{}
}

// runFormalStep runs a step of formal.yml from the root of the repository, as the job's
// checkout does, with only the given environment and PATH.
func runFormalStep(t *testing.T, step ciStep, env map[string]string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", "-c", step.Run)
	cmd.Dir = repoRoot()
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func checkedOutCommit(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("git", "-C", repoRoot(), "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatalf("git rev-parse HEAD: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// writeProofs writes the proof of every group of the matrix as formal.yml would, with the
// line it is given for each group's script.
func writeProofs(t *testing.T, line func(script string) string) string {
	t.Helper()
	dir := t.TempDir()
	for _, g := range formalMatrix(t) {
		if err := os.WriteFile(filepath.Join(dir, g.Group), []byte(line(g.Script)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func runPassedGroups(t *testing.T, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{filepath.Join(repoRoot(), "formal", "passed-groups.sh")}, args...)...)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return string(out), 0
	case errors.As(err, &exit):
		return string(out), exit.ExitCode()
	default:
		t.Fatalf("passed-groups.sh did not run: %v", err)
		return "", 0
	}
}

const proofCommit = "0123456789abcdef0123456789abcdef01234567"

func TestPassedGroupsAcceptsAQuickProofOfEveryGroupForTheCommit(t *testing.T) {
	dir := writeProofs(t, func(script string) string { return script + " quick " + proofCommit })
	if out, code := runPassedGroups(t, dir, proofCommit); code != 0 {
		t.Fatalf("exit %d, want 0:\n%s", code, out)
	}
}

func TestPassedGroupsRefusesAProofOfAnotherProfileOrCommit(t *testing.T) {
	const otherCommit = "fedcba9876543210fedcba9876543210fedcba98"
	cases := []struct {
		name  string
		line  func(script string) string
		names string
	}{
		{"the deep profile", func(s string) string { return s + " deep " + proofCommit }, "profile deep"},
		{"a profile nobody knows", func(s string) string { return s + " fast " + proofCommit }, "profile fast"},
		{"no profile and no commit", func(s string) string { return s }, "profile (none)"},
		{"another commit", func(s string) string { return s + " quick " + otherCommit }, "commit " + otherCommit},
		{"a malformed commit", func(s string) string { return s + " quick 0000000-not-this-commit" }, "commit 0000000-not-this-commit"},
		{"no commit", func(s string) string { return s + " quick" }, "commit (none)"},
		{"text after the commit", func(s string) string { return s + " quick " + proofCommit + " deep" }, "text after the commit: deep"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := writeProofs(t, func(s string) string { return s + " quick " + proofCommit })
			// One group's proof is wrong; every other one is right.
			wrong := formalMatrix(t)[0]
			if err := os.WriteFile(filepath.Join(dir, wrong.Group), []byte(c.line(wrong.Script)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			out, code := runPassedGroups(t, dir, proofCommit)
			if code != 1 || !strings.Contains(out, wrong.Group+": "+c.names) {
				t.Fatalf("exit %d, want 1 with %q:\n%s", code, wrong.Group+": "+c.names, out)
			}
		})
	}
}

func TestPassedGroupsRefusesACommitThatIsNotAFullSHA(t *testing.T) {
	dir := writeProofs(t, func(script string) string { return script + " quick " + proofCommit })
	for name, args := range map[string][]string{
		"no commit":        {dir},
		"an empty commit":  {dir, ""},
		"a short SHA":      {dir, proofCommit[:7]},
		"upper case":       {dir, strings.ToUpper(proofCommit)},
		"not hexadecimal":  {dir, "z123456789abcdef0123456789abcdef01234567"},
		"a SHA and a word": {dir, proofCommit + " quick"},
	} {
		t.Run(name, func(t *testing.T) {
			out, code := runPassedGroups(t, args...)
			if code != 2 || !strings.Contains(out, "not a full commit SHA") {
				t.Fatalf("exit %d, want 2 naming the commit:\n%s", code, out)
			}
		})
	}
}

// The proof a group's job records names the commit its checkout holds, which on a pull request
// is the head, not the merge commit GitHub puts in GITHUB_SHA, and the job "TLC (quick)"
// compares it with the commit its own checkout holds.
func TestFormalRecordsAndRequiresTheCommitTheRunCheckedOut(t *testing.T) {
	record := formalStep(t, "group", "Record that the group passed")
	verify := formalStep(t, "quick", "Every group the scripts know passed")
	head := checkedOutCommit(t)
	const mergeCommit = "1111111111111111111111111111111111111111"
	passed := filepath.Join(t.TempDir(), "formal-passed")
	for _, g := range formalMatrix(t) {
		out, err := runFormalStep(t, record, map[string]string{"JOB_GROUPS": g.Group, "SCRIPT": g.Script,
			"REUSED": "false", "PASSED": passed, "GITHUB_SHA": mergeCommit})
		if err != nil {
			t.Fatalf("record %s: %v:\n%s", g.Group, err, out)
		}
		proof, err := os.ReadFile(filepath.Join(passed, g.Group))
		if err != nil {
			t.Fatal(err)
		}
		if want := g.Script + " quick " + head + "\n"; string(proof) != want {
			t.Fatalf("proof of %s = %q, want %q", g.Group, proof, want)
		}
	}
	if out, err := runFormalStep(t, verify, map[string]string{"GROUPS_RESULT": "success", "PASSED": passed}); err != nil {
		t.Fatalf("the proofs of the checked out commit were refused: %v:\n%s", err, out)
	}

	other := writeProofs(t, func(script string) string { return script + " quick " + mergeCommit })
	if out, err := runFormalStep(t, verify, map[string]string{"GROUPS_RESULT": "success", "PASSED": other}); err == nil {
		t.Fatalf("proofs of another commit than the checkout's were accepted:\n%s", out)
	}
}

// A job of formal.yml can check several groups with one script (matrix.also). It checks every
// group even after one failed, fails if any did, and records a proof for each group only once
// all passed.
func TestAFormalJobChecksAndRecordsEachOfItsGroups(t *testing.T) {
	check := formalStep(t, "group", "Check the models of the group")
	record := formalStep(t, "group", "Record that the group passed")
	dir := t.TempDir()
	script := filepath.Join(dir, "check.sh")
	ran := filepath.Join(dir, "ran")
	fake := "#!/usr/bin/env bash\necho \"$FORMAL_GROUP $1\" >> " + ran + "\n[ \"$FORMAL_GROUP\" != second ]\n"
	if err := os.WriteFile(script, []byte(fake), 0o755); err != nil { //nolint:gosec // G306: an executable
		t.Fatal(err)
	}
	out, err := runFormalStep(t, check, map[string]string{"JOB_GROUPS": "first second third", "SCRIPT": script,
		"FORMAL_LOG_DIR": dir})
	if err == nil || !strings.Contains(out, "groups that failed: second") {
		t.Fatalf("a job whose second group failed: err = %v, want a failure naming it:\n%s", err, out)
	}
	got, err := os.ReadFile(ran) //nolint:gosec // G304: the test's own file
	if err != nil {
		t.Fatal(err)
	}
	if want := "first quick\nsecond quick\nthird quick\n"; string(got) != want {
		t.Fatalf("the job checked %q, want every group in order: %q", got, want)
	}

	passed := filepath.Join(dir, "passed")
	if out, err := runFormalStep(t, record, map[string]string{"JOB_GROUPS": "first second third ", "SCRIPT": script,
		"REUSED": "false", "PASSED": passed}); err != nil {
		t.Fatalf("record: %v:\n%s", err, out)
	}
	for _, group := range []string{"first", "second", "third"} {
		if proof, err := os.ReadFile(filepath.Join(passed, group)); err != nil || !strings.HasPrefix(string(proof), script+" quick ") {
			t.Errorf("proof of %s = %q, %v; want one naming %s and the profile quick", group, proof, err, script)
		}
	}
}
