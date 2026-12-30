// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package mutationtest runs the negative controls of a package's tests: each mutant breaks
// one guard of the production code, through a go test -overlay so no file changes, and runs
// the tests that name the guard. Each of them must fail. A mutant they all survive means the
// guard is not exercised; a mutant that does not build, or whose guard text is not found
// exactly once, fails too.
package mutationtest

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// failure matches the line a failing test prints: its file and line, then the message.
var failure = regexp.MustCompile(`^\s+\w+_test\.go:\d+: `)

// Edit replaces the only copy of From in File, with To. File is relative to the package under
// test, and may name a file of a package it imports. A file that is not Go source, such as a
// chart template, reaches the tests through FilesEnv: the code that reads it must look there.
type Edit struct{ File, From, To string }

// FilesEnv names the environment variable that carries, to the tests of a mutant, a JSON map
// from the absolute path of each mutated file that is not Go source to the path of its
// mutated copy.
const FilesEnv = "MUTATIONTEST_FILES"

// MutatedFiles reads FilesEnv: the mutated copy of each file that is not Go source, by the
// absolute path of the original. Outside a mutant it is empty.
func MutatedFiles() (map[string]string, error) {
	files := map[string]string{}
	if v := os.Getenv(FilesEnv); v != "" {
		if err := json.Unmarshal([]byte(v), &files); err != nil {
			return nil, fmt.Errorf("decode %s: %w", FilesEnv, err)
		}
	}
	return files, nil
}

// ShardEnv names the environment variable that splits a package's mutants across runs, as
// "i/n" for the i-th of n runs, i counted from zero: the run keeps the mutants whose index in
// the table leaves i when divided by n, so the n runs together run every mutant once. Unset,
// a run keeps every mutant. The CI job of the package declares one run per i
// (.github/workflows/ci.yml, operator-admission).
const ShardEnv = "MUTATIONTEST_SHARD"

// Shard parses a value of ShardEnv: index i and count n, with 0 <= i < n. The empty value is
// the one run of every mutant, 0 of 1.
func Shard(value string) (index, count int, err error) {
	if value == "" {
		return 0, 1, nil
	}
	i, n, ok := strings.Cut(value, "/")
	index, errI := strconv.Atoi(i)
	count, errN := strconv.Atoi(n)
	if !ok || errI != nil || errN != nil || count < 1 || index < 0 || index >= count {
		return 0, 0, fmt.Errorf("%s=%q: want i/n with 0 <= i < n, such as 0/3", ShardEnv, value)
	}
	return index, count, nil
}

// InShard reports whether the mutant at index m of the table runs in shard index of count.
func InShard(m, index, count int) bool { return m%count == index }

// OnlyEnv names the environment variable that holds the path of a file of mutant names, one
// per line: the run keeps exactly those mutants. A CI job whose shards are balanced by the
// measured time of each mutant writes it from its list of shards (operator-apply-kind.yml).
// It excludes ShardEnv.
const OnlyEnv = "MUTATIONTEST_ONLY"

// Selected returns the indexes of the mutants of the table a run keeps, given the values of
// ShardEnv and OnlyEnv. A name in the file of OnlyEnv that no mutant of the table has is an
// error, so a renamed mutant cannot drop out of every shard unnoticed.
func Selected(mutants []Mutant, shard, only string) ([]int, error) {
	if only != "" && shard != "" {
		return nil, fmt.Errorf("%s and %s are both set; a run takes one of them", OnlyEnv, ShardEnv)
	}
	if only == "" {
		index, count, err := Shard(shard)
		if err != nil {
			return nil, err
		}
		var kept []int
		for i := range mutants {
			if InShard(i, index, count) {
				kept = append(kept, i)
			}
		}
		return kept, nil
	}
	raw, err := os.ReadFile(only) //nolint:gosec // G304: the file the CI job names
	if err != nil {
		return nil, fmt.Errorf("%s: %w", OnlyEnv, err)
	}
	want := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		if line != "" {
			want[line] = true
		}
	}
	var kept []int
	for i, m := range mutants {
		if want[m.Name] {
			kept = append(kept, i)
			delete(want, m.Name)
		}
	}
	if len(want) > 0 {
		names := make([]string, 0, len(want))
		for name := range want {
			names = append(names, name)
		}
		slices.Sort(names)
		return nil, fmt.Errorf("%s names mutants the table does not have: %q", OnlyEnv, names)
	}
	return kept, nil
}

// Mutant is one broken guard.
type Mutant struct {
	Name  string
	Edits []Edit
	// CaughtBy are the tests that must fail with the mutant.
	CaughtBy []string
	// Cause, when set, must appear in the output of the failing tests: it says the tests
	// failed for the guard, not for an unrelated reason.
	Cause string
	// AnyCause, when set, holds causes of which one must appear: for a guard whose tests may
	// catch it at either of two points, depending on which of two controllers acts first.
	AnyCause []string
}

// Config is how the mutants run.
type Config struct {
	// Tags are the build tags of the package's tests.
	Tags []string
	// Parallel is how many mutants run at once; zero means four. Tests that share one
	// cluster run one at a time.
	Parallel int
	// Quiet: lines of the output that contain one of these are left out of the red log.
	Quiet []string
	// Env, when set, gives the environment the tests of the i-th mutant run with, on top of
	// this process's: for example, the address of a control plane the mutants share and the
	// name that keeps each mutant's fixtures apart.
	Env func(i int) []string
	// MutantTimeout, when set, bounds the tests of each mutant (go test -timeout): a mutant
	// that leaves its tests waiting fails alone, as hung, instead of running the package out
	// of its own timeout and hiding the verdict of every mutant after it.
	MutantTimeout time.Duration
	// After, when set, runs once the tests of the i-th mutant have exited, however they
	// exited: for example, to remove what the mutant left on a control plane the mutants
	// share. An error fails the mutant.
	After func(i int) error
}

// Run runs every mutant against the package in the current directory, four at a time. Lines
// of the output that contain one of quiet are left out of the red log.
func Run(t *testing.T, mutants []Mutant, quiet ...string) {
	t.Helper()
	RunWith(t, Config{Quiet: quiet}, mutants)
}

// RunWith runs every mutant against the package in the current directory, as cfg says.
func RunWith(t *testing.T, cfg Config, mutants []Mutant) {
	t.Helper()
	quiet := cfg.Quiet
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("the mutation controls need the go command: %v", err)
	}
	parallel := cfg.Parallel
	if parallel <= 0 {
		parallel = 4
	}
	shard, shards, err := Shard(os.Getenv(ShardEnv))
	if err != nil {
		t.Fatal(err)
	}
	kept, err := Selected(mutants, os.Getenv(ShardEnv), os.Getenv(OnlyEnv))
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case os.Getenv(OnlyEnv) != "":
		t.Logf("%d mutants named by %s", len(kept), OnlyEnv)
	case shards > 1:
		t.Logf("shard %d of %d: the mutants at the indexes that leave %d when divided by %d", shard, shards, shard, shards)
	}
	sem := make(chan struct{}, parallel)
	for _, i := range kept {
		m := mutants[i]
		var env []string
		if cfg.Env != nil {
			env = cfg.Env(i)
		}
		t.Run(m.Name, func(t *testing.T) {
			t.Parallel()
			sem <- struct{}{}
			defer func() { <-sem }()
			if cfg.After != nil {
				defer func() {
					if err := cfg.After(i); err != nil {
						t.Errorf("mutant %q: clean up after it: %v", m.Name, err)
					}
				}()
			}
			out, err := runMutant(t, dir, gobin, cfg.Tags, env, cfg.MutantTimeout, m)
			for _, problem := range Judge(m, out, err) {
				t.Errorf("mutant %q: %s", m.Name, problem)
			}
			// The red log: the first failure each mutant caused.
		lines:
			for _, line := range strings.Split(string(out), "\n") {
				if !failure.MatchString(line) {
					continue
				}
				for _, q := range quiet {
					if strings.Contains(line, q) {
						continue lines
					}
				}
				t.Logf("caught: %s", strings.TrimSpace(line))
				break
			}
		})
	}
}

func runMutant(t *testing.T, dir, gobin string, tags, env []string, timeout time.Duration, m Mutant) ([]byte, error) {
	t.Helper()
	mutated := map[string]string{}
	for _, e := range m.Edits {
		src, ok := mutated[e.File]
		if !ok {
			b, err := os.ReadFile(filepath.Join(dir, e.File)) //nolint:gosec // G304: a file of the package under test, named by its own mutant table
			if err != nil {
				t.Fatal(err)
			}
			src = string(b)
		}
		if n := strings.Count(src, e.From); n != 1 {
			t.Fatalf("%s holds %d copies of the guard %q: update the mutant with the code", e.File, n, e.From)
		}
		mutated[e.File] = strings.Replace(src, e.From, e.To, 1)
	}
	tmp := t.TempDir()
	replace := map[string]string{}
	files := map[string]string{}
	for file, src := range mutated {
		// One directory per mutated file keeps its base name, whatever package it is in.
		sub, err := os.MkdirTemp(tmp, "file")
		if err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(sub, filepath.Base(file))
		if err := os.WriteFile(out, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		if filepath.Ext(file) == ".go" {
			replace[filepath.Join(dir, file)] = out
		} else {
			files[filepath.Clean(filepath.Join(dir, file))] = out
		}
	}
	filesJSON, err := json.Marshal(files)
	if err != nil {
		t.Fatal(err)
	}
	overlay, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		t.Fatal(err)
	}
	ov := filepath.Join(tmp, "overlay.json")
	if err := os.WriteFile(ov, overlay, 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"test", "-count=1", "-overlay", ov, "-run", "^(" + strings.Join(m.CaughtBy, "|") + ")$"}
	if len(tags) > 0 {
		args = append(args, "-tags", strings.Join(tags, ","))
	}
	if timeout > 0 {
		args = append(args, "-timeout", timeout.String())
	}
	cmd := exec.Command(gobin, append(args, ".")...) //nolint:gosec // G204: the go command found on PATH, run on the package under test
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), env...), FilesEnv+"="+string(filesJSON))
	return cmd.CombinedOutput()
}

// Judge says why the run of a mutant does not show it caught, or nothing when it does. The
// run must fail, build, and fail in each test of CaughtBy, with Cause (or one of AnyCause)
// in its output. A test binary that fails before any test runs, as when its API server does
// not start or a webhook it serves does not answer TestMain, gives no verdict: its problem says
// so, and is never a catch nor a surviving mutant.
func Judge(m Mutant, out []byte, err error) []string {
	if err == nil {
		return []string{"survived:\n" + string(out)}
	}
	if strings.Contains(string(out), "[build failed]") || strings.Contains(string(out), "[setup failed]") {
		return []string{"does not build:\n" + string(out)}
	}
	// What a run printed after it hung proves nothing: only a failure before the timeout
	// counts.
	hung, timedOut := false, ""
	if i := strings.Index(string(out), hungMarker); i >= 0 {
		timedOut, _, _ = strings.Cut(string(out[i+len("panic: "):]), "\n")
		out, hung = out[:i], true
	}
	// A binary that exited before its first test, as when TestMain could not bring up what the
	// tests run on, printed no test's result: the run says nothing about the mutant, either way.
	if !hung && !anyTestFailed.Match(out) {
		return []string{"no verdict: the test binary exited before its tests ran, so the run neither catches nor misses the mutant; fix what the run needs (its output says what failed):\n" + string(out)}
	}
	var problems []string
	for _, name := range m.CaughtBy {
		if !regexp.MustCompile(`--- FAIL: ` + regexp.QuoteMeta(name) + `\b`).Match(out) {
			problems = append(problems, name+" did not fail:\n"+string(out))
		}
	}
	if m.Cause != "" && !strings.Contains(string(out), m.Cause) {
		problems = append(problems, fmt.Sprintf("the tests failed, but not with %q:\n%s", m.Cause, out))
	}
	if len(m.AnyCause) > 0 && !slices.ContainsFunc(m.AnyCause, func(c string) bool { return strings.Contains(string(out), c) }) {
		problems = append(problems, fmt.Sprintf("the tests failed, but with none of %q:\n%s", m.AnyCause, out))
	}
	// A run that hung before it showed the catch proves neither the catch nor its absence:
	// a test that is right and only slow times out the same way. It is inconclusive, never a
	// survivor, and still fails the catalog until the tests decide before the timeout.
	if len(problems) > 0 && hung {
		return []string{fmt.Sprintf("inconclusive: the %s before any test of %s failed for the mutant's cause, so the run shows neither the catch nor a survivor; "+
			"make the tests fail before the timeout, or give the mutant a Config.MutantTimeout its slowest runner meets. What ran before it:\n%s",
			timedOut, strings.Join(m.CaughtBy, ", "), out)}
	}
	return problems
}

// anyTestFailed matches the line go test prints for a test that failed, at any depth.
var anyTestFailed = regexp.MustCompile(`(?m)^\s*--- FAIL: `)

// hungMarker is how the go command's test binary reports a run past its -timeout.
const hungMarker = "panic: test timed out after "
