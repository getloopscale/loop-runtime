// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mutationtest_test

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// ciRun is one `go test` run of the operators module that CI makes: a step of a job of
// ci.yml, or of a workflow ci.yml calls, or one entry of a job's matrix.
type ciRun struct {
	Name     string   // job, and matrix shard when there is one
	Tags     []string // the -tags of the run
	Patterns []string // package patterns, relative to the module
	Run      string   // the -run of the run, "" for every test
	Mutants  string   // MUTATIONTEST_SHARD of the run
}

// workflowFile is the part of a GitHub Actions workflow the coverage check reads.
type workflowFile struct {
	Jobs map[string]struct {
		If       string `json:"if"`
		Uses     string `json:"uses"`
		Strategy struct {
			Matrix struct {
				Include []map[string]string `json:"include"`
			} `json:"matrix"`
		} `json:"strategy"`
		Steps []struct {
			WorkingDirectory string `json:"working-directory"`
			Run              string `json:"run"`
		} `json:"steps"`
	} `json:"jobs"`
}

var (
	// A job whose condition holds only on a pull request: the pull request tier's subset of
	// what the merge group runs (ci.yml's operators job). The merge group, which every
	// commit passes before it lands, runs each test once without it.
	pullRequestOnly = regexp.MustCompile(`^(github\.event\.pull_request\.draft != true && \()?github\.event_name == 'pull_request' && `)
	goTestLine      = regexp.MustCompile(`(?m)^\s*go test\b(.*)$`)
	tagsFlag        = regexp.MustCompile(`-tags[ =]([A-Za-z0-9_,]+)`)
)

// ciRuns returns the `go test` runs of module that the workflow entry, in the directory
// workflows, makes. A job that calls a workflow of the repository contributes the runs of
// that workflow. checkout is the path the jobs check the repository out to, which prefixes
// their working directories.
func ciRuns(t *testing.T, workflows, entry, module, checkout string) []ciRun {
	t.Helper()
	var runs []ciRun
	var read func(file string, depth int)
	read = func(file string, depth int) {
		raw, err := os.ReadFile(filepath.Join(workflows, file)) //nolint:gosec // G304: a workflow of this repository
		if err != nil {
			t.Fatal(err)
		}
		var wf workflowFile
		if err := yaml.Unmarshal(raw, &wf); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		names := make([]string, 0, len(wf.Jobs))
		for name := range wf.Jobs {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			job := wf.Jobs[name]
			if pullRequestOnly.MatchString(strings.TrimSpace(job.If)) {
				continue
			}
			if called, ok := strings.CutPrefix(job.Uses, "./.github/workflows/"); ok && depth == 0 {
				read(called, depth+1)
				continue
			}
			for _, step := range job.Steps {
				if filepath.Clean(strings.TrimPrefix(step.WorkingDirectory, checkout+"/")) != module {
					continue
				}
				for _, line := range goTestLine.FindAllStringSubmatch(step.Run, -1) {
					run := ciRun{Name: file + ":" + name}
					if m := tagsFlag.FindStringSubmatch(line[1]); m != nil {
						run.Tags = strings.Split(m[1], ",")
					}
					for field := range strings.FieldsSeq(line[1]) {
						if strings.HasPrefix(field, "./") {
							run.Patterns = append(run.Patterns, field)
						}
					}
					if len(run.Patterns) > 0 {
						runs = append(runs, run)
						continue
					}
					// The packages come from the job's matrix.
					if len(job.Strategy.Matrix.Include) == 0 {
						t.Fatalf("%s: job %s runs go test on no package and has no matrix", file, name)
					}
					for _, entry := range job.Strategy.Matrix.Include {
						shard := run
						shard.Name = file + ":" + name + "/" + entry["shard"]
						shard.Patterns = strings.Fields(entry["packages"])
						shard.Run = entry["run"]
						shard.Mutants = entry["mutants"]
						if len(shard.Patterns) == 0 {
							t.Fatalf("%s: shard %s of job %s names no package", file, entry["shard"], name)
						}
						runs = append(runs, shard)
					}
				}
			}
		}
	}
	read(entry, 0)
	return runs
}

// testPackages lists, with go list, the packages of the module at dir that have test files
// under no tag or under one of the tag sets, as directories relative to dir.
func testPackages(t *testing.T, dir string, tagSets [][]string) []string {
	t.Helper()
	dir, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, tags := range append([][]string{nil}, tagSets...) {
		args := []string{"list", "-f", "{{if or .TestGoFiles .XTestGoFiles}}{{.Dir}}{{end}}"}
		if len(tags) > 0 {
			args = append(args, "-tags="+strings.Join(tags, ","))
		}
		cmd := exec.Command("go", append(args, "./...")...) //nolint:gosec // G204: fixed arguments
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOOS=linux", "GOARCH=amd64")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("go %s in %s: %v\n%s", strings.Join(args, " "), dir, err, stderr.String())
		}
		for line := range strings.Lines(string(out)) {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			rel, err := filepath.Rel(dir, line)
			if err != nil {
				t.Fatal(err)
			}
			seen[rel] = true
		}
	}
	dirs := make([]string, 0, len(seen))
	for d := range seen {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	return dirs
}

// taggedTest is a top-level test and the build constraint of its file.
type taggedTest struct {
	Name       string
	Constraint constraint.Expr // nil when the file has none
}

// testsOf lists the top-level tests of a package directory with their files' constraints.
func testsOf(t *testing.T, dir string) []taggedTest {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	var tests []taggedTest
	fset := token.NewFileSet()
	for _, file := range files {
		f, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution|parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		var expr constraint.Expr
		for _, group := range f.Comments {
			if group.Pos() > f.Package {
				break
			}
			for _, c := range group.List {
				if constraint.IsGoBuild(c.Text) {
					if expr, err = constraint.Parse(c.Text); err != nil {
						t.Fatalf("%s: %v", file, err)
					}
				}
			}
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "Test") && fn.Name.Name != "TestMain" && isTestSignature(fn) {
				tests = append(tests, taggedTest{Name: fn.Name.Name, Constraint: expr})
			}
		}
	}
	return tests
}

// builds reports whether a run with tags compiles a file with constraint on linux/amd64,
// the runners CI uses.
func builds(expr constraint.Expr, tags []string) bool {
	if expr == nil {
		return true
	}
	return expr.Eval(func(tag string) bool {
		switch {
		case tag == "linux" || tag == "amd64" || tag == "unix" || tag == "gc" || strings.HasPrefix(tag, "go1."):
			return true
		}
		return slices.Contains(tags, tag)
	})
}

// patternCovers reports whether a go test pattern relative to the module, ./x/ or ./x/...,
// selects the package at dir.
func patternCovers(pattern, dir string) bool {
	base, recursive := strings.CutSuffix(strings.TrimSuffix(pattern, "/"), "/...")
	base = filepath.Clean(base)
	if base == dir {
		return true
	}
	return recursive && (base == "." || strings.HasPrefix(dir, base+string(filepath.Separator)))
}

// coverageProblems checks that every top-level test of every package of the module at dir
// that has tests runs in exactly one of runs, compiled with the run's tags and selected by
// its -run. TestMutationsAreCaught may run in several runs that split its mutants; the
// split itself is checked by checkMutantShards.
func coverageProblems(t *testing.T, dir string, runs []ciRun) []string {
	t.Helper()
	var tagSets [][]string
	for _, r := range runs {
		if len(r.Tags) > 0 {
			tagSets = append(tagSets, r.Tags)
		}
	}
	var problems []string
	for _, pkg := range testPackages(t, dir, tagSets) {
		tests := testsOf(t, filepath.Join(dir, pkg))
		if len(tests) == 0 {
			continue
		}
		for _, test := range tests {
			var in []string
			for _, r := range runs {
				covered := slices.ContainsFunc(r.Patterns, func(p string) bool { return patternCovers(p, pkg) })
				if covered && builds(test.Constraint, r.Tags) && runsTest(t, ciShard{Shard: r.Name, Run: r.Run}, test.Name) {
					in = append(in, r.Name)
				}
			}
			switch {
			case len(in) == 0:
				problems = append(problems, fmt.Sprintf("%s of %s runs in no CI job", test.Name, pkg))
			case len(in) > 1 && test.Name != "TestMutationsAreCaught":
				problems = append(problems, fmt.Sprintf("%s of %s runs in %d CI jobs: %s", test.Name, pkg, len(in), strings.Join(in, ", ")))
			}
		}
	}
	return problems
}

// Every test of every package of the operators module runs in exactly one job or shard of
// CI, under the build tags of that job: a package that joins no job would merge with its
// tests never run, and one that joins two runs its tests twice.
func TestEveryOperatorsTestRunsInExactlyOneCIJob(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	runs := ciRuns(t, filepath.Join(root, ".github", "workflows"), "ci.yml", "operators", "loop-runtime")
	if len(runs) == 0 {
		t.Fatal("found no go test run of the operators module in ci.yml: this test checked nothing")
	}
	for _, p := range coverageProblems(t, filepath.Join(root, "operators"), runs) {
		t.Error(p)
	}
}

// The check finds a package that no run names, a test that two runs select, and a test
// behind a build tag that only a run without the tag names.
func TestTheCoverageCheckFindsATestPackageOutsideEveryJob(t *testing.T) {
	root := filepath.Join("testdata", "cicoverage")
	runs := ciRuns(t, filepath.Join(root, "workflows"), "ci.yml", "module", "checkout")

	got := coverageProblems(t, filepath.Join(root, "module"), runs)

	want := []string{
		"TestInNoJob of outside runs in no CI job",
		"TestInTwoShards of twice runs in 2 CI jobs: ci.yml:units/one, ci.yml:units/two",
		"TestBehindTheTag of tagged runs in no CI job",
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("problems =\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}
