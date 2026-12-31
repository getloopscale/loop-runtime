// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// In the merge queue the mutants and the quick TLC models run only where the lot's changes
// reach them: an operator package's mutants when a file they read changed (gate-mutants.sh
// reach, as the heavy-run gate asks it), the workflow run guards' mutants when a migration or an
// integration test changed, and a group of TLA+ models when one of the inputs its key covers
// changed (formal_group_inputs.py). Everywhere else, the nightly run, a push and a dispatch,
// everything runs. The merge group's changes are "<status>\t<path>" lines, git's A, M and D.

// scopedMutants runs .github/scripts/scoped_mutants.sh with args from dir.
func scopedMutants(t *testing.T, dir string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{filepath.Join(repoRoot(), ".github", "scripts", "scoped_mutants.sh")}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=", "GOPROXY=off")
	return exitOf(t, cmd)
}

func writeChanges(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "changed")
	body := strings.Join(lines, "\n")
	if body != "" {
		body += "\n"
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// mutantsScopeTree is the gate's mutants fixture with plain's mutants failing, so a run of them
// shows, and a test of plain that is not a mutant.
func mutantsScopeTree(t *testing.T) *gateTree {
	t.Helper()
	g := gateMutantsTree(t)
	g.write("operators/internal/plain/mutation_test.go", "package plain\n\nimport \"testing\"\n\nfunc TestMutationsAreCaught(t *testing.T) { t.Fatal(\"plain's mutants ran\") }\n\nfunc TestPlainHolds(t *testing.T) {}\n")
	return g
}

func TestTheMergeQueueRunsOnlyTheMutantsItsChangesReach(t *testing.T) {
	g := mutantsScopeTree(t)
	operators := filepath.Join(g.dir, "operators")
	chart := writeChanges(t, "M\tcharts/policies/templates/guard.yaml")

	out, code := scopedMutants(t, operators, "operators", g.dir, chart, "-", "./internal/guard/", "./internal/plain/")
	if code != 0 || !strings.Contains(out, "--- PASS: TestMutationsAreCaught") || !strings.Contains(out, "--- PASS: TestPlainHolds") || strings.Contains(out, "plain's mutants ran") {
		t.Errorf("a lot that changes what guard's mutants read exited %d, want guard's mutants and plain's other tests to run, and not plain's mutants:\n%s", code, out)
	}
	out, code = scopedMutants(t, operators, "operators", g.dir, chart, "^TestMutationsAreCaught$", "./internal/plain/")
	if code != 0 || strings.Contains(out, "plain's mutants ran") || !strings.Contains(out, "nightly") {
		t.Errorf("a shard of mutants the lot does not reach exited %d, want no test run and a line naming the nightly run:\n%s", code, out)
	}
	out, code = scopedMutants(t, operators, "operators", g.dir, "all", "-", "./internal/guard/", "./internal/plain/")
	if code == 0 || !strings.Contains(out, "plain's mutants ran") {
		t.Errorf("with every change (outside the merge queue) it exited %d, want every mutant run:\n%s", code, out)
	}
}

// A lot whose changes cannot be read is every change: scoped_mutants.sh never narrows on doubt.
func TestTheMergeQueueRunsEveryMutantWhenItCannotReadTheChanges(t *testing.T) {
	g := mutantsScopeTree(t)
	out, code := scopedMutants(t, filepath.Join(g.dir, "operators"), "operators", g.dir, filepath.Join(t.TempDir(), "missing"), "-", "./internal/plain/")
	if code == 0 {
		t.Errorf("a missing list of changes exited 0, want a failure:\n%s", out)
	}
}

func TestTheMergeQueueRunsTheWorkflowRunGuardMutantsOnlyWhenItTouchesThem(t *testing.T) {
	cases := []struct {
		changes []string
		want    string
	}{
		{[]string{"M\tapi/internal/db/migrations/000130_x.up.sql"}, "run"},
		{[]string{"A\tapi/tests/integration/new_test.go"}, "run"},
		{[]string{"M\tapi/internal/web/web.go", "M\tcharts/c/values.yaml"}, "skip"},
		{nil, "skip"},
	}
	for _, c := range cases {
		out, code := scopedMutants(t, t.TempDir(), "api-guards", writeChanges(t, c.changes...))
		if code != 0 || strings.TrimSpace(out) != c.want {
			t.Errorf("api-guards over %q exited %d with %q, want %q", c.changes, code, out, c.want)
		}
	}
	if out, code := scopedMutants(t, t.TempDir(), "api-guards", "all"); code != 0 || strings.TrimSpace(out) != "run" {
		t.Errorf("api-guards over every change exited %d with %q, want run", code, out)
	}
}

// The operator-admission step of ci.yml runs its packages through scoped_mutants.sh with the
// merge group's changes, and every mutant when it has none.
func TestTheOperatorAdmissionStepScopesItsMutants(t *testing.T) {
	var step ciStep
	for _, s := range ciJobs(t, "ci.yml")["operator-admission"].Steps {
		if s.Name == "Admission tests" {
			step = s
		}
	}
	if step.Run == "" {
		t.Fatal("ci.yml's operator-admission has no step \"Admission tests\"")
	}
	g := mutantsScopeTree(t)
	g.write(".github/scripts/scoped_mutants.sh", readRepoFile(t, ".github", "scripts", "scoped_mutants.sh"))
	g.write("infra/tools/heavy-gate/gate-mutants.sh", readRepoFile(t, "infra", "tools", "heavy-gate", "gate-mutants.sh"))
	run := func(changes string) (string, int) {
		cmd := exec.Command("bash", "-c", step.Run)
		cmd.Dir = filepath.Join(g.dir, "operators")
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=", "GOPROXY=off", "PACKAGES=./internal/guard/ ./internal/plain/", "RUN=", "MUTATIONTEST_SHARD=", "CHANGES="+changes)
		return exitOf(t, cmd)
	}
	if out, code := run(writeChanges(t, "M\tcharts/policies/templates/guard.yaml")); code != 0 || strings.Contains(out, "plain's mutants ran") {
		t.Errorf("the step over a lot that does not reach plain exited %d, want plain's mutants left out:\n%s", code, out)
	}
	if out, code := run("all"); code == 0 || !strings.Contains(out, "plain's mutants ran") {
		t.Errorf("the step with every change exited %d, want every mutant run:\n%s", code, out)
	}
}

// formal_group_inputs.py touched says whether a lot changes an input of a group's key: one of
// its files, a workflow block's file, or the names of a directory the key holds (a file added
// to it or removed from it). A file of the directory that only changed is no input.
func TestTheMergeQueueChecksOnlyTheModelsItTouches(t *testing.T) {
	inputs := map[string]any{"groups": map[string]any{"g": map[string]any{"inputs": map[string]string{
		"p:formal/delivery/A.tla":                  "1",
		"p:formal/delivery/a.cfg":                  "2",
		"p:formal/delivery":                        "3",
		"b:.github/workflows/formal.yml#jobs.group": "4",
		"r:java":                                   "21",
	}}}}
	body, err := json.Marshal(inputs)
	if err != nil {
		t.Fatal(err)
	}
	inputsFile := filepath.Join(t.TempDir(), "inputs.json")
	if err := os.WriteFile(inputsFile, body, 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		changes []string
		want    string
	}{
		{[]string{"M\tformal/delivery/A.tla"}, "touched=true"},
		{[]string{"M\tformal/delivery/a.cfg"}, "touched=true"},
		{[]string{"A\tformal/delivery/C.tla"}, "touched=true"},
		{[]string{"D\tformal/delivery/old.cfg"}, "touched=true"},
		{[]string{"M\t.github/workflows/formal.yml"}, "touched=true"},
		{[]string{"M\tformal/delivery/B.tla", "M\tapi/x.go"}, "touched=false"},
		{nil, "touched=false"},
	}
	for _, c := range cases {
		cmd := exec.Command("python3", filepath.Join(repoRoot(), ".github", "scripts", "formal_group_inputs.py"), "touched", "--inputs", inputsFile, "--changed", writeChanges(t, c.changes...))
		// What it prints for GITHUB_OUTPUT, without the line on stderr that names the input.
		stdout, err := cmd.Output()
		out, code := string(stdout), 0
		if err != nil {
			code = 1
		}
		if code != 0 || strings.TrimSpace(out) != c.want {
			t.Errorf("touched over %q exited %d with %q, want %q", c.changes, code, out, c.want)
		}
	}
}

// A group the merge group does not touch records a proof that says so, naming the base its
// result stands on, and "TLC (quick)" accepts it as it accepts a reused one.
func TestAnUntouchedGroupRecordsAProofTheQuickJobAccepts(t *testing.T) {
	record := formalStep(t, "group", "Record that the group passed")
	verify := formalStep(t, "quick", "Every group the scripts know passed")
	head := checkedOutCommit(t)
	base := strings.Repeat("b", 40)
	passed := filepath.Join(t.TempDir(), "formal-passed")
	for _, g := range formalMatrix(t) {
		out, err := runFormalStep(t, record, map[string]string{"JOB_GROUPS": g.Group, "SCRIPT": g.Script,
			"REUSED": "false", "TOUCHED": "false", "MERGE_GROUP_BASE": base, "PASSED": passed})
		if err != nil {
			t.Fatalf("record %s: %v:\n%s", g.Group, err, out)
		}
		proof, err := os.ReadFile(filepath.Join(passed, g.Group))
		if err != nil {
			t.Fatal(err)
		}
		if want := g.Script + " quick " + head + " untouched " + base + "\n"; string(proof) != want {
			t.Fatalf("proof of %s = %q, want %q", g.Group, proof, want)
		}
	}
	if out, err := runFormalStep(t, verify, map[string]string{"GROUPS_RESULT": "success", "PASSED": passed}); err != nil {
		t.Fatalf("the proofs of untouched groups were refused: %v:\n%s", err, out)
	}
}

// The formal step that decides whether a group runs reads the changes ci.yml passes, and with
// none (a push, a dispatch, the nightly run) every group runs.
func TestAFormalGroupRunsUnlessTheMergeGroupLeavesItUntouched(t *testing.T) {
	step := formalStep(t, "group", "Whether the merge group touches the group")
	if out, err := runFormalStep(t, step, map[string]string{"CHANGED": "", "INPUTS": "/nonexistent", "GITHUB_OUTPUT": "/dev/stdout"}); err != nil || strings.TrimSpace(out) != "touched=true" {
		t.Errorf("with no changes the step said %q (%v), want touched=true", out, err)
	}
	for _, name := range []string{"Watch what the checks read", "Check the models of the group", "Hold what the checks read to the key"} {
		if s := formalStep(t, "group", name); !strings.Contains(s.If, "steps.touched.outputs.touched == 'true'") {
			t.Errorf("formal.yml's step %q runs whether or not the merge group touches the group: if %q", name, s.If)
		}
	}
	if with := ciJobs(t, "ci.yml")["formal-models"].With; with == nil || !strings.Contains(with["changed"].(string), "merge_group") {
		t.Errorf("ci.yml's formal-models passes formal.yml no changes of the merge group: with %v", with)
	}
}

// merge_group_changes.sh turns the compare of a merge group with its base into the changes the
// scoped jobs read, a rename as the old path removed and the new one added. A lot the API lists
// in part, or an API that does not answer, gives no changes, and then everything runs.
func TestTheMergeGroupChangesComeFromTheCompareOfItsBase(t *testing.T) {
	answer := func(status int, body string) (string, int) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/repos/o/r/compare/"+strings.Repeat("b", 40)+"..."+strings.Repeat("h", 40) {
				http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
				return
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		defer srv.Close()
		cmd := exec.Command("bash", filepath.Join(repoRoot(), ".github", "scripts", "merge_group_changes.sh"))
		cmd.Env = append(os.Environ(), "GITHUB_TOKEN=t", "GITHUB_API_URL="+srv.URL, "GITHUB_REPOSITORY=o/r",
			"BASE="+strings.Repeat("b", 40), "HEAD_SHA="+strings.Repeat("h", 40))
		return exitOf(t, cmd)
	}
	out, code := answer(http.StatusOK, `{"files":[{"status":"modified","filename":"a.go"},{"status":"added","filename":"b.go"},{"status":"removed","filename":"c.go"},{"status":"renamed","filename":"e.go","previous_filename":"d.go"}]}`)
	if want := "changed=[\"M\\ta.go\",\"A\\tb.go\",\"D\\tc.go\",\"D\\td.go\",\"A\\te.go\"]"; code != 0 || strings.TrimSpace(out) != want {
		t.Errorf("the compare gave %q (exit %d), want %q", out, code, want)
	}
	var files []string
	for i := 0; i < 300; i++ {
		files = append(files, `{"status":"modified","filename":"f.go"}`)
	}
	empty := func(out string) bool { return slices.Contains(strings.Split(out, "\n"), "changed=") }
	if out, code := answer(http.StatusOK, `{"files":[`+strings.Join(files, ",")+`]}`); code != 0 || !empty(out) {
		t.Errorf("a lot of 300 files gave %q (exit %d), want no changes", out, code)
	}
	if out, code := answer(http.StatusInternalServerError, `{}`); code != 0 || !empty(out) {
		t.Errorf("an API error gave %q (exit %d), want no changes", out, code)
	}
}
