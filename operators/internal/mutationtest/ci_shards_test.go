// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mutationtest_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// ciShard is one entry of the operator-admission matrix in .github/workflows/ci.yml.
type ciShard struct {
	Shard    string `json:"shard"`
	Packages string `json:"packages"`
	Run      string `json:"run"`
	Mutants  string `json:"mutants"`
}

// The operator-admission job runs the envtest packages in shards, and splits the mutants of
// a package across some of them (#1311). Every top-level test of every package it names runs
// in some shard, the mutants of a split package run in shards 0 to n-1 of one n, each once,
// and CI gate requires a pass from every shard, so no test and no mutant leaves CI unnoticed.
func TestEveryEnvtestTestAndMutantRunsInAShardCIGateRequires(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	raw, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var ci struct {
		Jobs map[string]struct {
			Name     string            `json:"name"`
			Outputs  map[string]string `json:"outputs"`
			Strategy struct {
				Matrix struct {
					Include []ciShard `json:"include"`
				} `json:"matrix"`
			} `json:"strategy"`
			Steps []struct {
				Env map[string]string `json:"env"`
				Run string            `json:"run"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &ci); err != nil {
		t.Fatal(err)
	}
	job, ok := ci.Jobs["operator-admission"]
	if !ok || len(job.Strategy.Matrix.Include) == 0 {
		t.Fatal("ci.yml has no operator-admission job with a matrix of shards")
	}
	shards := job.Strategy.Matrix.Include

	var gate string
	for _, j := range ci.Jobs {
		if j.Name == "CI gate" {
			for _, step := range j.Steps {
				gate += step.Run
				for _, v := range step.Env {
					gate += "\n" + v
				}
			}
		}
	}
	if gate == "" {
		t.Fatal("ci.yml has no CI gate job")
	}
	names := map[string]bool{}
	for _, s := range shards {
		if names[s.Shard] {
			t.Errorf("two shards are named %s", s.Shard)
		}
		names[s.Shard] = true
		if got, want := job.Outputs[s.Shard], "${{ steps.passed.outputs."+s.Shard+" }}"; got != want {
			t.Errorf("the output %s of operator-admission is %q, want %q", s.Shard, got, want)
		}
		if !strings.Contains(gate, "needs.operator-admission.outputs."+s.Shard+" }}") {
			t.Errorf("CI gate does not read whether shard %s passed", s.Shard)
		}
	}
	for output := range job.Outputs {
		if !names[output] {
			t.Errorf("operator-admission has an output %s that no shard reports", output)
		}
	}

	operators := filepath.Join(root, "operators")
	runs := map[string][]ciShard{} // package directory, from operators/, to the shards that run it
	for _, s := range shards {
		for _, pattern := range strings.Fields(s.Packages) {
			for _, dir := range packageDirs(t, operators, pattern) {
				runs[dir] = append(runs[dir], s)
			}
		}
	}
	for _, dir := range envtestPackages(t, operators) {
		if _, ok := runs[dir]; !ok {
			t.Errorf("%s runs envtest tests, and no shard of operator-admission runs it", dir)
		}
	}
	for dir, in := range runs {
		tests := topLevelTests(t, filepath.Join(operators, dir))
		for _, test := range tests {
			if !slices.ContainsFunc(in, func(s ciShard) bool { return runsTest(t, s, test) }) {
				t.Errorf("%s of %s runs in no shard of operator-admission", test, dir)
			}
		}
		if slices.Contains(tests, "TestMutationsAreCaught") {
			checkMutantShards(t, dir, in)
		}
	}
}

// checkMutantShards wants the shards that run a package's mutants to split them in one n,
// each index from 0 to n-1 once, or one shard to run them all.
func checkMutantShards(t *testing.T, dir string, in []ciShard) {
	t.Helper()
	count, seen := 0, map[int]string{}
	for _, s := range in {
		if !runsTest(t, s, "TestMutationsAreCaught") {
			continue
		}
		index, n, err := mutationtest.Shard(s.Mutants)
		if err != nil {
			t.Errorf("shard %s: %v", s.Shard, err)
			continue
		}
		if count == 0 {
			count = n
		}
		if n != count {
			t.Errorf("the mutants of %s are split in %d by one shard and %d by %s", dir, count, n, s.Shard)
		}
		if other, dup := seen[index]; dup {
			t.Errorf("the mutants of %s at shard %d/%d run in both %s and %s", dir, index, n, other, s.Shard)
		}
		seen[index] = s.Shard
	}
	for index := range count {
		if _, ok := seen[index]; !ok {
			t.Errorf("no shard runs the mutants of %s at shard %d/%d", dir, index, count)
		}
	}
}

// envtestPackages lists the directories under operators/internal whose test files without a
// build constraint start envtest: they read KUBEBUILDER_ASSETS or use internal/celltest. Tests
// behind a build tag (kind, eks) run in jobs of their own.
func envtestPackages(t *testing.T, operators string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(operators, "internal", "*", "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, file := range files {
		src, err := os.ReadFile(file) //nolint:gosec // G304: a test file of this module
		if err != nil {
			t.Fatal(err)
		}
		text := string(src)
		if strings.Contains(text, "\n//go:build ") || strings.HasPrefix(text, "//go:build ") {
			continue
		}
		if !strings.Contains(text, "KUBEBUILDER_ASSETS") && !strings.Contains(text, `"github.com/getloopscale/loop-runtime/operators/internal/celltest"`) {
			continue
		}
		rel, err := filepath.Rel(operators, filepath.Dir(file))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(dirs, rel) {
			dirs = append(dirs, rel)
		}
	}
	if len(dirs) == 0 {
		t.Fatal("found no envtest package under operators/internal: this test checked nothing")
	}
	return dirs
}

// runsTest reports whether the shard's -run selects the top-level test.
func runsTest(t *testing.T, s ciShard, test string) bool {
	t.Helper()
	if s.Run == "" {
		return true
	}
	re, err := regexp.Compile(s.Run)
	if err != nil {
		t.Fatalf("shard %s: run %q: %v", s.Shard, s.Run, err)
	}
	return re.MatchString(test)
}

// packageDirs expands a go test pattern relative to operators/, ./x/ or ./x/..., to the
// directories under operators/ that hold test files.
func packageDirs(t *testing.T, operators, pattern string) []string {
	t.Helper()
	base, recursive := strings.CutSuffix(strings.TrimSuffix(pattern, "/"), "/...")
	base = filepath.Clean(base)
	if !recursive {
		return []string{base}
	}
	var dirs []string
	err := filepath.WalkDir(filepath.Join(operators, base), func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		if matches, _ := filepath.Glob(filepath.Join(path, "*_test.go")); len(matches) > 0 {
			rel, err := filepath.Rel(operators, path)
			if err != nil {
				return err
			}
			dirs = append(dirs, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return dirs
}

// topLevelTests lists the Test functions of a directory's test files, whatever their build
// tags.
func topLevelTests(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatalf("%s has no test files", dir)
	}
	var tests []string
	fset := token.NewFileSet()
	for _, file := range files {
		f, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "Test") && fn.Name.Name != "TestMain" && isTestSignature(fn) {
				tests = append(tests, fn.Name.Name)
			}
		}
	}
	return tests
}

func isTestSignature(fn *ast.FuncDecl) bool {
	params := fn.Type.Params.List
	if len(params) != 1 {
		return false
	}
	star, ok := params[0].Type.(*ast.StarExpr)
	return ok && fmt.Sprint(star.X) == "&{testing T}"
}
