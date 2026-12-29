// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package cishards splits the tests of an infra/tests package across shards of the go job in
// .github/workflows/ci.yml, by measured time, and checks the split: every top-level test of
// the package in exactly one shard, each shard under its ceiling, and ci.yml running exactly
// those shards. A package's own test calls Check; -update-ci-shards rewrites its list.
package cishards

import (
	"bufio"
	"cmp"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// ListFile is each package's list, relative to the package directory: shard, test and
// measured seconds per line.
const ListFile = "testdata/ci-shards.tsv"

// NewTestSeconds is what a test with no measurement yet is assumed to take.
const NewTestSeconds = 1.0

// Config names a package of infra/tests and how CI shards it.
type Config struct {
	// Package is the directory under infra/tests, as ci.yml's test-package names it.
	Package string
	// Count is how many shards ci.yml runs for it: infra-<Package>-0 to Count-1.
	Count int
	// Ceiling bounds each shard's measured seconds.
	Ceiling float64
	// Workflow is the path of ci.yml from the package directory.
	Workflow string
}

// Entry is one line of a list.
type Entry struct {
	Shard   int
	Test    string
	Seconds float64
}

// Check runs from the package's own test, in its directory. With a non-empty updateLog, the
// list is first rewritten from that go test -v log.
func Check(t *testing.T, cfg Config, updateLog string) {
	t.Helper()
	tests := TopLevelTests(t, ".")
	if updateLog != "" {
		measured := Measured(t, updateLog)
		previous := map[string]float64{}
		if _, err := os.Stat(ListFile); err == nil {
			for _, e := range Read(t, ListFile) {
				previous[e.Test] = e.Seconds
			}
		}
		entries, load := Split(tests, previous, measured, cfg.Count)
		Write(t, ListFile, entries)
		t.Logf("wrote %s: shards measured at %.0f s", ListFile, load)
	}

	listed := map[string]int{}
	load := make([]float64, cfg.Count)
	for _, e := range Read(t, ListFile) {
		if e.Shard < 0 || e.Shard >= cfg.Count {
			t.Errorf("%s is in shard %d, want 0 to %d", e.Test, e.Shard, cfg.Count-1)
			continue
		}
		if other, dup := listed[e.Test]; dup {
			t.Errorf("%s is in shard %d and shard %d", e.Test, other, e.Shard)
		}
		listed[e.Test] = e.Shard
		load[e.Shard] += e.Seconds
	}
	for _, name := range tests {
		if _, ok := listed[name]; !ok {
			t.Errorf("%s runs in no CI shard: add it to %s", name, ListFile)
		}
	}
	for name := range listed {
		if !slices.Contains(tests, name) {
			t.Errorf("%s names %s, which is not a test of this package", ListFile, name)
		}
	}
	for shard, seconds := range load {
		if seconds >= cfg.Ceiling {
			t.Errorf("shard %d is measured at %.0f s, at or over %.0f s: split the list again", shard, seconds, cfg.Ceiling)
		}
	}
	checkCI(t, cfg)
}

// checkCI wants the go job of ci.yml to run shards infra-<package>-0 to n-1, each once, on
// the infra shard's Go cache without saving it, one step to run them, and no other step to
// run the package whole.
func checkCI(t *testing.T, cfg Config) {
	t.Helper()
	raw, err := os.ReadFile(cfg.Workflow)
	if err != nil {
		t.Fatal(err)
	}
	var ci struct {
		Jobs map[string]struct {
			Strategy struct {
				Matrix struct {
					Include []map[string]any `json:"include"`
				} `json:"matrix"`
			} `json:"strategy"`
			Steps []struct {
				If  string `json:"if"`
				Run string `json:"run"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &ci); err != nil {
		t.Fatal(err)
	}
	job, ok := ci.Jobs["go"]
	if !ok {
		t.Fatal("ci.yml has no go job")
	}
	prefix := "infra-" + cfg.Package + "-"
	seen := map[int]bool{}
	for _, entry := range job.Strategy.Matrix.Include {
		name := fmt.Sprint(entry["shard"])
		if fmt.Sprint(entry["test-package"]) != cfg.Package {
			if strings.HasPrefix(name, prefix) {
				t.Errorf("shard %s does not carry test-package: %s", name, cfg.Package)
			}
			continue
		}
		index, err := strconv.Atoi(strings.TrimPrefix(name, prefix))
		if err != nil || !strings.HasPrefix(name, prefix) || fmt.Sprint(entry["package-shard"]) != strconv.Itoa(index) {
			t.Errorf("shard %s of %s is not named %s<n> with package-shard: <n>", name, cfg.Package, prefix)
			continue
		}
		if seen[index] {
			t.Errorf("two shards are named %s", name)
		}
		seen[index] = true
		// More copies of a Go cache of about 500 MB would crowd the repository's cache.
		if entry["cache-scope"] != "infra" || entry["cache-save"] != false {
			t.Errorf("shard %s must restore the infra cache and save none, got cache-scope %v and cache-save %v",
				name, entry["cache-scope"], entry["cache-save"])
		}
	}
	for index := range cfg.Count {
		if !seen[index] {
			t.Errorf("the go job of ci.yml has no shard %s%d", prefix, index)
		}
	}
	if len(seen) != cfg.Count {
		t.Errorf("the go job of ci.yml has %d shards of %s, the list %d", len(seen), cfg.Package, cfg.Count)
	}

	runsList := false
	own := cfg.Package + "/" + ListFile
	wantIf := "matrix.test-package == '" + cfg.Package + "'"
	whole := regexp.MustCompile(`go test [^\n]*\./` + regexp.QuoteMeta(cfg.Package) + `/( |$)`)
	for _, step := range job.Steps {
		if strings.Contains(step.Run, own) {
			runsList = true
			if step.If != wantIf {
				t.Errorf("the step that runs %s runs on %q, want %q", own, step.If, wantIf)
			}
			continue
		}
		if whole.MatchString(step.Run) && !strings.Contains(step.Run, "-tags ") {
			t.Errorf("a step of the go job runs ./%s/ whole, outside the shards: %q", cfg.Package, step.Run)
		}
	}
	if !runsList {
		t.Errorf("no step of the go job runs the tests of %s", own)
	}
}

// TopLevelTests lists the Test functions of the package's files in dir without a build
// constraint, the ones a plain go test builds.
func TopLevelTests(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	var tests []string
	fset := token.NewFileSet()
	for _, file := range files {
		f, err := parser.ParseFile(fset, file, nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		if hasBuildConstraint(f) {
			continue
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, "Test") || fn.Name.Name == "TestMain" {
				continue
			}
			if params := fn.Type.Params.List; len(params) == 1 {
				if star, ok := params[0].Type.(*ast.StarExpr); ok {
					if sel, ok := star.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "T" {
						tests = append(tests, fn.Name.Name)
					}
				}
			}
		}
	}
	if len(tests) == 0 {
		t.Fatalf("found no test in %s: this check checked nothing", dir)
	}
	slices.Sort(tests)
	return tests
}

func hasBuildConstraint(f *ast.File) bool {
	for _, group := range f.Comments {
		if group.Pos() >= f.Package {
			break
		}
		for _, c := range group.List {
			if strings.HasPrefix(c.Text, "//go:build ") {
				return true
			}
		}
	}
	return false
}

// Read parses a list.
func Read(t *testing.T, path string) []Entry {
	t.Helper()
	raw, err := os.ReadFile(path) //nolint:gosec // G304: the package's own list
	if err != nil {
		t.Fatal(err)
	}
	var entries []Entry
	for i, line := range strings.Split(string(raw), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 3 {
			t.Fatalf("%s:%d: want shard, test and seconds separated by tabs, got %q", path, i+1, line)
		}
		shard, err1 := strconv.Atoi(fields[0])
		seconds, err2 := strconv.ParseFloat(fields[2], 64)
		if err1 != nil || err2 != nil {
			t.Fatalf("%s:%d: %q", path, i+1, line)
		}
		entries = append(entries, Entry{Shard: shard, Test: fields[1], Seconds: seconds})
	}
	return entries
}

// topLevelResult matches a top-level test's PASS line of go test -v, with or without the
// timestamp GitHub Actions puts in front of each line of a job's log.
var topLevelResult = regexp.MustCompile(`^(?:\S+Z )?--- PASS: (Test[^/\s]+) \(([0-9.]+)s\)\s*$`)

// Measured reads the time of each top-level test that passed from a go test -v log. A test
// that failed may have stopped early, so its time says nothing about its share of a shard.
func Measured(t *testing.T, logPath string) map[string]float64 {
	t.Helper()
	f, err := os.Open(logPath) //nolint:gosec // G304: a log the caller names
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	seconds := map[string]float64{}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1<<20), 1<<24)
	for scanner.Scan() {
		if m := topLevelResult.FindStringSubmatch(scanner.Text()); m != nil {
			s, err := strconv.ParseFloat(m[2], 64)
			if err != nil {
				t.Fatal(err)
			}
			seconds[m[1]] = s
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if len(seconds) == 0 {
		t.Fatalf("%s has no top-level test result: is it a go test -v log?", logPath)
	}
	return seconds
}

// Split puts the longest test first into the lightest shard. A test's time is the measured
// one, else the previous list's, else NewTestSeconds.
func Split(tests []string, previous, measured map[string]float64, count int) ([]Entry, []float64) {
	entries := make([]Entry, 0, len(tests))
	for _, name := range tests {
		s, ok := measured[name]
		if !ok {
			s, ok = previous[name]
		}
		if !ok {
			s = NewTestSeconds
		}
		entries = append(entries, Entry{Test: name, Seconds: s})
	}
	slices.SortFunc(entries, func(a, b Entry) int {
		return cmp.Or(cmp.Compare(b.Seconds, a.Seconds), strings.Compare(a.Test, b.Test))
	})
	load := make([]float64, count)
	for i := range entries {
		lightest := 0
		for s := range load {
			if load[s] < load[lightest] {
				lightest = s
			}
		}
		entries[i].Shard = lightest
		load[lightest] += entries[i].Seconds
	}
	slices.SortFunc(entries, func(a, b Entry) int {
		return cmp.Or(cmp.Compare(a.Shard, b.Shard), strings.Compare(a.Test, b.Test))
	})
	return entries, load
}

// Write writes a list.
func Write(t *testing.T, path string, entries []Entry) {
	t.Helper()
	var b strings.Builder
	b.WriteString("# The shards of this package in the go job of .github/workflows/ci.yml: shard, test, measured seconds.\n")
	b.WriteString("# Generated by the package's CI shard test with -update-ci-shards from a go test -v log.\n")
	for _, e := range entries {
		fmt.Fprintf(&b, "%d\t%s\t%.2f\n", e.Shard, e.Test, e.Seconds)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}
