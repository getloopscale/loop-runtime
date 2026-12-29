// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mutationtest_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// A mutant counts as caught only when the run failed in each test it names, for its cause.
// A run that failed for any other reason, the API server of envtest not starting for one, is
// a problem of the run.
func TestOnlyTheNamedFailureCatchesAMutant(t *testing.T) {
	m := mutationtest.Mutant{Name: "a guard removed", CaughtBy: []string{"TestGuard"}, Cause: "want refused"}
	failed := errors.New("exit status 1")
	for _, tc := range []struct {
		name   string
		out    string
		err    error
		caught bool
	}{
		{"the named test fails for the cause", "--- FAIL: TestGuard (0.10s)\n    guard_test.go:12: allowed, want refused\nFAIL\n", failed, true},
		{"the tests pass", "ok  \tpkg\t0.1s\n", nil, false},
		{"the mutant does not build", "FAIL\tpkg [build failed]\n", failed, false},
		{"envtest does not start", "start envtest: unable to start control plane itself: failed to start the controlplane. retried 5 times\nFAIL\tpkg\t60.0s\n", failed, false},
		{"another test fails", "--- FAIL: TestOther (0.10s)\n    other_test.go:3: want refused\nFAIL\n", failed, false},
		{"a test whose name starts with the named one fails", "--- FAIL: TestGuardian (0.10s)\n    guard_test.go:12: want refused\nFAIL\n", failed, false},
		{"the named test fails for another reason", "--- FAIL: TestGuard (0.10s)\n    guard_test.go:9: timed out waiting for the namespace\nFAIL\n", failed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			problems := mutationtest.Judge(m, []byte(tc.out), tc.err)
			if caught := len(problems) == 0; caught != tc.caught {
				t.Fatalf("caught %v, want %v: %s", caught, tc.caught, strings.Join(problems, "; "))
			}
		})
	}
}

// A test binary that exits before its first test, as when TestMain cannot get the webhook it
// serves to answer, ran none of the tests that name the mutant. The run says nothing about the
// mutant: the problem names that, and none of the words of a mutant that survived.
func TestARunThatEndsBeforeItsTestsGivesNoVerdict(t *testing.T) {
	m := mutationtest.Mutant{Name: "a guard removed", CaughtBy: []string{"TestGuard", "TestOther"}, Cause: "want refused"}
	failed := errors.New("exit status 2")
	for _, out := range []string{
		"Internal error occurred: failed calling webhook \"guard.example\": failed to call webhook: Post \"https://127.0.0.1:46791/guard?timeout=10s\": context deadline exceeded\nFAIL\tpkg\t18.352s\n",
		"start envtest: default namespace didn't register within deadline: context deadline exceeded\nFAIL\tpkg\t34.794s\n",
	} {
		problems := mutationtest.Judge(m, []byte(out), failed)
		if len(problems) != 1 || !strings.HasPrefix(problems[0], "no verdict: the test binary exited before its tests ran") {
			t.Fatalf("a run that ended before its tests: want one problem that says it gives no verdict, got %q", problems)
		}
		if strings.Contains(problems[0], "did not fail") || strings.Contains(problems[0], "but not with") {
			t.Fatalf("a run that ended before its tests is reported in the words of a surviving mutant: %q", problems[0])
		}
		if !strings.Contains(problems[0], "context deadline exceeded") {
			t.Fatalf("the problem leaves out the run's output: %q", problems[0])
		}
	}
}

// A mutant whose tests run past its timeout is a hung mutant: it counts as killed only when its
// tests failed for its cause before it hung, and otherwise the problem says it is inconclusive, so one
// mutant stuck waiting neither passes for caught nor holds up the others' verdict.
func TestAHungMutantCountsAsKilledOnlyIfItsTestFailed(t *testing.T) {
	m := mutationtest.Mutant{Name: "a guard removed", CaughtBy: []string{"TestGuard"}, Cause: "want refused"}
	failed := errors.New("exit status 2")
	hung := "panic: test timed out after 4m0s\n\trunning tests:\n\t\tTestGuard (4m0s)\n"
	problems := mutationtest.Judge(m, []byte(hung), failed)
	if len(problems) == 0 || !strings.HasPrefix(problems[0], "inconclusive: ") {
		t.Fatalf("a mutant that hung before its test failed: %q", problems)
	}
	late := "--- FAIL: TestGuard (0.10s)\n    guard_test.go:12: unrelated failure\n" + hung + "    diagnostic: want refused\n"
	if problems := mutationtest.Judge(m, []byte(late), failed); len(problems) == 0 || !strings.HasPrefix(problems[0], "inconclusive: ") {
		t.Fatalf("a mutant whose cause shows only after it hung: %q", problems)
	}
	caught := "--- FAIL: TestGuard (0.10s)\n    guard_test.go:12: allowed, want refused\n" + hung
	if problems := mutationtest.Judge(m, []byte(caught), failed); len(problems) != 0 {
		t.Fatalf("a mutant whose test failed for its cause before the run hung: %q", problems)
	}
}

// A mutant whose tests run past the timeout before they show the catch is inconclusive: the
// run proves neither that the tests catch it nor that they miss it. The verdict says so, in
// one problem that names the timeout, and never reads as a survivor, "did not fail", which
// would send whoever reads it after a test that is right and only slow.
func TestAMutantThatTimesOutIsInconclusiveNeverSurvived(t *testing.T) {
	m := mutationtest.Mutant{Name: "a guard removed", CaughtBy: []string{"TestGuard"}, Cause: "want refused"}
	failed := errors.New("exit status 2")
	hung := "panic: test timed out after 10m0s\n\trunning tests:\n\t\tTestGuard (10m0s)\n"
	for _, tc := range []struct{ name, out string }{
		{"no test failed before the timeout", hung},
		{"the test failed for another reason before it", "--- FAIL: TestGuard (0.10s)\n    guard_test.go:12: unrelated failure\n" + hung + "    diagnostic: want refused\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			problems := mutationtest.Judge(m, []byte(tc.out), failed)
			if len(problems) != 1 || !strings.HasPrefix(problems[0], "inconclusive: ") || !strings.Contains(problems[0], "timed out after 10m0s") {
				t.Fatalf("want one problem, inconclusive and naming the timeout: %q", problems)
			}
			if strings.Contains(problems[0], "did not fail") || strings.Contains(problems[0], "survived") {
				t.Fatalf("a mutant that timed out reads as a survivor: %q", problems[0])
			}
		})
	}
}

// The n shards of a table run each of its mutants exactly once, and a malformed shard is an
// error, never a run of no mutant or of all of them.
func TestShardsRunEveryMutantOnce(t *testing.T) {
	for _, count := range []int{1, 2, 3, 7} {
		for m := range 100 {
			runs := 0
			for index := range count {
				if mutationtest.InShard(m, index, count) {
					runs++
				}
			}
			if runs != 1 {
				t.Errorf("mutant %d runs in %d of %d shards, want 1", m, runs, count)
			}
		}
	}
	for value, want := range map[string][2]int{"": {0, 1}, "0/3": {0, 3}, "2/3": {2, 3}} {
		index, count, err := mutationtest.Shard(value)
		if err != nil || index != want[0] || count != want[1] {
			t.Errorf("Shard(%q) = %d, %d, %v, want %d, %d", value, index, count, err, want[0], want[1])
		}
	}
	for _, value := range []string{"3/3", "-1/3", "1/0", "1", "a/3", "1/b", "1/3/4"} {
		if _, _, err := mutationtest.Shard(value); err == nil {
			t.Errorf("Shard(%q) is no error, want one", value)
		}
	}
}

// A run keeps exactly the mutants the file of MUTATIONTEST_ONLY names, refuses a name the table
// does not have, and refuses to be given a shard as well.
func TestOnlyTheNamedMutantsRun(t *testing.T) {
	table := []mutationtest.Mutant{{Name: "a"}, {Name: "b c"}, {Name: "d"}}
	only := func(lines string) string {
		path := filepath.Join(t.TempDir(), "only")
		if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	got, err := mutationtest.Selected(table, "", only("d\nb c\n"))
	if err != nil || !slices.Equal(got, []int{1, 2}) {
		t.Errorf("Selected(d, b c) = %v, %v; want [1 2]", got, err)
	}
	if got, err := mutationtest.Selected(table, "", only("")); err != nil || len(got) != 0 {
		t.Errorf("Selected(empty file) = %v, %v; want no mutant", got, err)
	}
	if _, err := mutationtest.Selected(table, "", only("a\nrenamed\n")); err == nil || !strings.Contains(err.Error(), "renamed") {
		t.Errorf("Selected(a name the table does not have) = %v; want an error naming it", err)
	}
	if _, err := mutationtest.Selected(table, "0/2", only("a\n")); err == nil {
		t.Error("Selected with a shard and a file is no error; want one")
	}
	if _, err := mutationtest.Selected(table, "", filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("Selected with a missing file is no error; want one")
	}
	if got, err := mutationtest.Selected(table, "1/2", ""); err != nil || !slices.Equal(got, []int{1}) {
		t.Errorf("Selected(shard 1/2) = %v, %v; want [1]", got, err)
	}
}
