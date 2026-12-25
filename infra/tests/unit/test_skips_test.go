// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A test of the api or pkg modules that skips in CI never runs: 89 of them called t.Skip when
// a database or a service was missing, no job gave them one, and they merged green for months
// (#1368). Only api/internal/servicetest may skip, for a test whose service the job does not
// provide, and every package that uses it runs in a step of ci.yml that lists the service in
// LOOP_RUNTIME_TEST_SERVICES, where the missing service fails the test instead.
// api/tests/integration has its own switch, LOOP_RUNTIME_RLS_AUDIT_REQUIRE, which the
// tenant-isolation job sets.

const servicetestImport = "github.com/getloopscale/loop-runtime/api/internal/servicetest"

// skipExemptDirs are the directories, relative to the repository, whose tests may skip.
var skipExemptDirs = []string{"api/internal/servicetest", "api/tests/integration"}

// skipProblems lists the calls to Skip, Skipf and SkipNow in the test files under the
// modules of root, outside skipExemptDirs. A skip inside `if testing.Short()` is allowed:
// no CI run passes -short (TestNoCIRunOfTheAPIIsShort).
func skipProblems(t *testing.T, root string, modules []string) (problems []string, services map[string][]string) {
	t.Helper()
	services = map[string][]string{} // package directory -> services its tests ask for
	for _, module := range modules {
		err := filepath.WalkDir(filepath.Join(root, module), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			if d.IsDir() {
				if d.Name() == "testdata" || d.Name() == "node_modules" || slices.Contains(skipExemptDirs, rel) {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, "_test.go") {
				return nil
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			servicetestName := ""
			for _, imp := range f.Imports {
				if strings.Trim(imp.Path.Value, `"`) == servicetestImport {
					servicetestName = "servicetest"
					if imp.Name != nil {
						servicetestName = imp.Name.Name
					}
				}
			}
			var short []ast.Node // the bodies of `if testing.Short()`
			ast.Inspect(f, func(n ast.Node) bool {
				if ifs, ok := n.(*ast.IfStmt); ok && isTestingShort(ifs.Cond) {
					short = append(short, ifs.Body)
				}
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if pkg, ok := sel.X.(*ast.Ident); ok && servicetestName != "" && pkg.Name == servicetestName && sel.Sel.Name == "Address" && len(call.Args) == 3 {
					if svc, ok := call.Args[1].(*ast.SelectorExpr); ok {
						dir := filepath.Dir(rel)
						name := strings.ToLower(svc.Sel.Name)
						if !slices.Contains(services[dir], name) {
							services[dir] = append(services[dir], name)
						}
					}
					return true
				}
				switch sel.Sel.Name {
				case "Skip", "Skipf", "SkipNow":
				default:
					return true
				}
				for _, body := range short {
					if call.Pos() >= body.Pos() && call.End() <= body.End() {
						return true
					}
				}
				problems = append(problems, fmt.Sprintf("%s:%d calls %s: a test skipped in CI never runs; ask for its service with servicetest.Address", rel, fset.Position(call.Pos()).Line, sel.Sel.Name))
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return problems, services
}

func isTestingShort(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "testing" && sel.Sel.Name == "Short"
}

// serviceStep is a step of a workflow that runs go test with LOOP_RUNTIME_TEST_SERVICES set.
type serviceStep struct {
	Job      string
	Services []string
	Patterns []string // package patterns, relative to the repository
}

var goTestPatterns = regexp.MustCompile(`(?m)^\s*go test\b(.*)$`)

// serviceSteps reads the steps of workflow whose env sets LOOP_RUNTIME_TEST_SERVICES, with the
// go test patterns they run, relative to the repository checked out at checkout.
func serviceSteps(t *testing.T, workflow, checkout string) []serviceStep {
	t.Helper()
	raw, err := os.ReadFile(workflow) //nolint:gosec // G304: a workflow of this repository or a fixture
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]struct {
			Env   map[string]string `yaml:"env"`
			Steps []struct {
				Run              string            `yaml:"run"`
				Env              map[string]string `yaml:"env"`
				WorkingDirectory string            `yaml:"working-directory"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatal(err)
	}
	var steps []serviceStep
	for name, job := range wf.Jobs {
		for _, step := range job.Steps {
			services := step.Env["LOOP_RUNTIME_TEST_SERVICES"]
			if services == "" {
				services = job.Env["LOOP_RUNTIME_TEST_SERVICES"]
			}
			if services == "" {
				continue
			}
			dir := strings.TrimPrefix(strings.TrimPrefix(step.WorkingDirectory, checkout), "/")
			s := serviceStep{Job: name, Services: strings.Split(services, ",")}
			for _, line := range goTestPatterns.FindAllStringSubmatch(step.Run, -1) {
				for field := range strings.FieldsSeq(line[1]) {
					if strings.HasPrefix(field, "./") {
						s.Patterns = append(s.Patterns, filepath.Join(dir, field))
					}
				}
			}
			steps = append(steps, s)
		}
	}
	sort.Slice(steps, func(i, j int) bool { return steps[i].Job < steps[j].Job })
	return steps
}

func patternSelects(pattern, dir string) bool {
	base, recursive := strings.CutSuffix(pattern, "/...")
	base = filepath.Clean(base)
	return base == dir || recursive && strings.HasPrefix(dir, base+string(filepath.Separator))
}

// serviceProblems lists the packages whose tests ask for a service that no step listing it runs.
func serviceProblems(services map[string][]string, steps []serviceStep) []string {
	var problems []string
	dirs := make([]string, 0, len(services))
	for dir := range services {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	for _, dir := range dirs {
		for _, service := range services[dir] {
			ran := slices.ContainsFunc(steps, func(s serviceStep) bool {
				return slices.Contains(s.Services, service) && slices.ContainsFunc(s.Patterns, func(p string) bool { return patternSelects(p, dir) })
			})
			if !ran {
				problems = append(problems, fmt.Sprintf("%s asks for %s, and no step of ci.yml with LOOP_RUNTIME_TEST_SERVICES=%s runs it", dir, service, service))
			}
		}
	}
	return problems
}

func TestNoAPIOrPkgTestSkipsInCI(t *testing.T) {
	root := repoRoot()
	problems, services := skipProblems(t, root, []string{"api", "pkg"})
	if len(services) == 0 {
		t.Error("no package asks servicetest for a service: the database tests have nowhere to run")
	}
	problems = append(problems, serviceProblems(services, serviceSteps(t, filepath.Join(root, ".github", "workflows", "ci.yml"), "loop-runtime"))...)
	for _, p := range problems {
		t.Error(p)
	}
}

// The checks find a bare skip and a package whose service no step provides, and accept a
// skip under testing.Short and a package a step with its service runs.
func TestTheSkipCheckFindsASkipAndAServiceNoJobProvides(t *testing.T) {
	root := filepath.Join("testdata", "testskips")
	problems, services := skipProblems(t, root, []string{"api"})
	problems = append(problems, serviceProblems(services, serviceSteps(t, filepath.Join(root, "ci.yml"), "checkout"))...)
	want := []string{
		"api/bare/bare_test.go:9 calls Skip: a test skipped in CI never runs; ask for its service with servicetest.Address",
		"api/nojob asks for gitea, and no step of ci.yml with LOOP_RUNTIME_TEST_SERVICES=gitea runs it",
		"api/withjob/othersvc asks for gitea, and no step of ci.yml with LOOP_RUNTIME_TEST_SERVICES=gitea runs it",
	}
	if !slices.Equal(problems, want) {
		t.Fatalf("problems =\n  %s\nwant\n  %s", strings.Join(problems, "\n  "), strings.Join(want, "\n  "))
	}
}

// No CI run of the api module passes -short, so a skip under testing.Short runs in CI.
func TestNoCIRunOfTheAPIIsShort(t *testing.T) {
	for name, job := range ciJobs(t, "ci.yml") {
		for _, step := range job.Steps {
			for _, line := range goTestPatterns.FindAllStringSubmatch(step.Run, -1) {
				if strings.Contains(line[1], "-short") {
					t.Errorf("job %s, step %q, runs go test -short", name, step.Name)
				}
			}
		}
	}
}

var goTestEnvtest = regexp.MustCompile(`(?m)^\s*go test\b.*-tags[ =]envtest\b(.*)$`)

// envtestProblems lists the packages under the modules of root with a test file built only
// with the envtest tag that no `go test -tags envtest` line of workflow selects: without the
// tag those tests do not even compile, so nothing else would run them.
func envtestProblems(t *testing.T, root string, modules []string, workflow string) []string {
	t.Helper()
	raw, err := os.ReadFile(workflow) //nolint:gosec // G304: a workflow of this repository or a fixture
	if err != nil {
		t.Fatal(err)
	}
	var patterns []string
	for _, line := range goTestEnvtest.FindAllStringSubmatch(string(raw), -1) {
		for field := range strings.FieldsSeq(line[1]) {
			if strings.HasPrefix(field, "./") {
				patterns = append(patterns, filepath.Clean(field))
			}
		}
	}
	dirs := map[string]bool{}
	for _, module := range modules {
		err := filepath.WalkDir(filepath.Join(root, module), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && (d.Name() == "testdata" || d.Name() == "node_modules") {
				return filepath.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ParseComments|parser.PackageClauseOnly)
			if err != nil {
				return err
			}
			for _, group := range f.Comments {
				if group.Pos() >= f.Package {
					break
				}
				for _, c := range group.List {
					if strings.HasPrefix(c.Text, "//go:build") && strings.Contains(c.Text, "envtest") {
						rel, _ := filepath.Rel(root, filepath.Dir(path))
						dirs[rel] = true
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var problems []string
	for dir := range dirs {
		if !slices.ContainsFunc(patterns, func(p string) bool { return patternSelects(p, dir) }) {
			problems = append(problems, fmt.Sprintf("%s has envtest tests, and no go test -tags envtest line of %s runs it", dir, filepath.Base(workflow)))
		}
	}
	sort.Strings(problems)
	return problems
}

func TestEveryEnvtestPackageOfTheAPIRunsInCI(t *testing.T) {
	root := repoRoot()
	for _, p := range envtestProblems(t, root, []string{"api", "pkg"}, filepath.Join(root, ".github", "workflows", "ci.yml")) {
		t.Error(p)
	}
}

func TestTheEnvtestCheckFindsAPackageNoStepRuns(t *testing.T) {
	root := filepath.Join("testdata", "testskips")
	got := envtestProblems(t, root, []string{"api"}, filepath.Join(root, "ci.yml"))
	want := []string{"api/envtestonly has envtest tests, and no go test -tags envtest line of ci.yml runs it"}
	if !slices.Equal(got, want) {
		t.Fatalf("problems = %q, want %q", got, want)
	}
}
