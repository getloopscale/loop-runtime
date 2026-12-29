// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A package of infra/tests that no workflow runs breaks without a pull request seeing it: the
// helm_render suites drifted behind their charts and merged green (#1076, #1516). Every package
// with tests either runs in a `go test` line of a workflow, under build tags that give it test
// files, or is listed here with the reason it stays out of CI. A package whose `live` tests need
// the staging host counts as run when its other tests are.
var infraPackagesOutsideCI = map[string]string{
	"chaos": "every test injects faults with Chaos Mesh into a running cluster (LOOP_RUNTIME_CHAOS_TEST=1)",
}

// allInfraTestTags are every build tag a test file under infra/tests asks for.
var allInfraTestTags = []string{"awsemulator", "eks", "helm_render", "kind", "live", "matrixissues", "postgres"}

// infraTestRun is one `go test` line run from infra/tests: its build tags and its package patterns.
type infraTestRun struct {
	workflow string
	tags     []string
	patterns []string
}

// infraTestRuns reads the `go test` lines that every workflow runs in infra/tests. A step runs in
// its working-directory, and a line starting with `cd <dir>` moves the lines after it.
func infraTestRuns(t *testing.T) []infraTestRun {
	t.Helper()
	workflows, err := filepath.Glob(filepath.Join(repoRoot(), ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var runs []infraTestRun
	for _, file := range workflows {
		var wf struct {
			Jobs map[string]struct {
				Steps []struct {
					Run              string `yaml:"run"`
					WorkingDirectory string `yaml:"working-directory"`
				} `yaml:"steps"`
			} `yaml:"jobs"`
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(data, &wf); err != nil {
			t.Fatalf("%s: %v", filepath.Base(file), err)
		}
		for _, job := range wf.Jobs {
			for _, step := range job.Steps {
				dir := strings.TrimPrefix(step.WorkingDirectory, "loop-runtime/")
				for _, line := range executedLines(strings.ReplaceAll(step.Run, "\\\n", " ")) {
					for _, command := range strings.Split(strings.Trim(line, "()"), "&&") {
						fields := strings.Fields(command)
						switch {
						case len(fields) == 2 && fields[0] == "cd":
							dir = path.Clean(path.Join(dir, strings.TrimPrefix(fields[1], "loop-runtime/")))
						case len(fields) > 2 && fields[0] == "go" && fields[1] == "test" && dir == "infra/tests":
							runs = append(runs, parseGoTest(filepath.Base(file), fields[2:]))
						}
					}
				}
			}
		}
	}
	return runs
}

// parseGoTest reads the build tags and the package patterns of the arguments of `go test`.
func parseGoTest(workflow string, args []string) infraTestRun {
	run := infraTestRun{workflow: workflow}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-tags" && i+1 < len(args):
			i++
			run.tags = strings.Split(args[i], ",")
		case strings.HasPrefix(arg, "-tags="):
			run.tags = strings.Split(strings.TrimPrefix(arg, "-tags="), ",")
		case arg == "-run" || arg == "-skip" || arg == "-timeout" || arg == "-p":
			i++
		case strings.HasPrefix(arg, "./"):
			run.patterns = append(run.patterns, arg)
		}
	}
	return run
}

// packagesWithTests lists the packages that have test files under tags, as paths relative to
// infra/tests.
func packagesWithTests(t *testing.T, tags []string, patterns ...string) []string {
	t.Helper()
	args := []string{"list", "-tags", strings.Join(tags, ","),
		"-f", "{{if or .TestGoFiles .XTestGoFiles}}{{.Dir}}{{end}}"}
	cmd := exec.Command("go", append(args, patterns...)...)
	cmd.Dir = filepath.Join(repoRoot(), "infra", "tests")
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.Output()
	if err != nil {
		stderr := ""
		if exit, ok := err.(*exec.ExitError); ok {
			stderr = string(exit.Stderr)
		}
		t.Fatalf("go %s: %v\n%s", strings.Join(append(args, patterns...), " "), err, stderr)
	}
	var packages []string
	for _, dir := range strings.Fields(string(out)) {
		rel, err := filepath.Rel(cmd.Dir, dir)
		if err != nil {
			t.Fatal(err)
		}
		packages = append(packages, filepath.ToSlash(rel))
	}
	sort.Strings(packages)
	return packages
}

func TestEveryInfraTestPackageRunsInCIOrSaysWhyNot(t *testing.T) {
	runs := infraTestRuns(t)
	if len(runs) == 0 {
		t.Fatal("no workflow runs go test in infra/tests")
	}
	ran := map[string][]string{} // package -> the workflows whose go test lines run its tests
	for _, run := range runs {
		for _, pkg := range packagesWithTests(t, run.tags, run.patterns...) {
			ran[pkg] = append(ran[pkg], run.workflow)
		}
	}
	for _, pkg := range packagesWithTests(t, allInfraTestTags, "./...") {
		why, excluded := infraPackagesOutsideCI[pkg]
		switch {
		case len(ran[pkg]) == 0 && !excluded:
			t.Errorf("./%s/ has tests that no workflow runs: add it to a go test line with the build tags its tests need, or to infraPackagesOutsideCI with the reason", pkg)
		case len(ran[pkg]) > 0 && excluded:
			t.Errorf("./%s/ runs in %s, so it is no longer outside CI (%q): take it out of infraPackagesOutsideCI", pkg, strings.Join(ran[pkg], ", "), why)
		}
	}
	all := packagesWithTests(t, allInfraTestTags, "./...")
	for pkg := range infraPackagesOutsideCI {
		if !slices.Contains(all, pkg) {
			t.Errorf("infraPackagesOutsideCI lists ./%s/, which has no tests", pkg)
		}
	}
}
