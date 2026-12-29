// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"bufio"
	"cmp"
	"flag"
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

// This package outgrew go test's default 10 minute timeout in one CI job: run 52499649164
// killed it at 600 s, after green runs of 386 s to 583 s. CI runs it in the infra-unit
// shards of the go job instead, each with the tests ci-shards.tsv gives it.
const (
	unitShardsFile   = "testdata/ci-shards.tsv"
	unitShardPrefix  = "infra-unit-"
	unitShardCeiling = 300.0 // seconds: half of go test's default timeout
	newTestSeconds   = 1.0   // what a test with no measurement yet is assumed to take
	unitShardCount   = 3
)

var updateCIShards = flag.String("update-ci-shards", "",
	"rewrite "+unitShardsFile+" from a go test -v log of this package's CI shards, split by measured time")

type unitShardEntry struct {
	Shard   int
	Test    string
	Seconds float64
}

// Every top-level test of this package runs in exactly one infra-unit shard of CI, the
// shards in ci.yml are exactly those of the list, and no shard is measured at more than
// half the timeout. A new test fails here until the list names it: run
// `go test ./unit/ -run TestEveryUnitTestRunsInExactlyOneCIShard -update-ci-shards <log>`
// with the -v log of the shards, or add it by hand to the lightest one.
func TestEveryUnitTestRunsInExactlyOneCIShard(t *testing.T) {
	tests := unitTopLevelTests(t)
	if *updateCIShards != "" {
		writeUnitShards(t, tests, *updateCIShards)
	}
	entries := readUnitShards(t)

	listed := map[string]int{}
	load := make([]float64, unitShardCount)
	for _, e := range entries {
		if e.Shard < 0 || e.Shard >= unitShardCount {
			t.Errorf("%s is in shard %d, want 0 to %d", e.Test, e.Shard, unitShardCount-1)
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
			t.Errorf("%s runs in no CI shard: add it to %s", name, unitShardsFile)
		}
	}
	for name := range listed {
		if !slices.Contains(tests, name) {
			t.Errorf("%s names %s, which is not a test of this package", unitShardsFile, name)
		}
	}
	for shard, seconds := range load {
		if seconds >= unitShardCeiling {
			t.Errorf("shard %d is measured at %.0f s, at or over %.0f s: split the list again", shard, seconds, unitShardCeiling)
		}
	}

	checkUnitShardsInCI(t)
}

// checkUnitShardsInCI wants the go job of ci.yml to run shards infra-unit-0 to n-1, each
// once, on the infra shard's Go cache without saving it, and the infra shard and no other
// to leave this package out.
func checkUnitShardsInCI(t *testing.T) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "workflows", "ci.yml"))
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
	seen := map[int]bool{}
	for _, entry := range job.Strategy.Matrix.Include {
		name := fmt.Sprint(entry["shard"])
		if !strings.HasPrefix(name, unitShardPrefix) {
			continue
		}
		index, err := strconv.Atoi(strings.TrimPrefix(name, unitShardPrefix))
		if err != nil || fmt.Sprint(entry["unit-shard"]) != strconv.Itoa(index) {
			t.Errorf("shard %s does not carry unit-shard: %d", name, index)
			continue
		}
		if seen[index] {
			t.Errorf("two shards are named %s", name)
		}
		seen[index] = true
		// Three more copies of a cache of about 500 MB would crowd the repository's cache.
		if entry["cache-scope"] != "infra" || entry["cache-save"] != false {
			t.Errorf("shard %s must restore the infra cache and save none, got cache-scope %v and cache-save %v",
				name, entry["cache-scope"], entry["cache-save"])
		}
	}
	for index := range unitShardCount {
		if !seen[index] {
			t.Errorf("the go job of ci.yml has no shard %s%d", unitShardPrefix, index)
		}
	}
	if len(seen) != unitShardCount {
		t.Errorf("the go job of ci.yml has %d infra-unit shards, the list %d", len(seen), unitShardCount)
	}

	runsList := false
	for _, step := range job.Steps {
		if strings.Contains(step.Run, unitShardsFile) {
			runsList = true
			if !strings.Contains(step.If, unitShardPrefix) {
				t.Errorf("the step that runs %s is not limited to the infra-unit shards: if %q", unitShardsFile, step.If)
			}
			continue
		}
		if regexp.MustCompile(`go test [^\n]*\./unit/( |$)`).MatchString(step.Run) && !strings.Contains(step.Run, "-tags ") {
			t.Errorf("a step of the go job runs ./unit/ whole, outside the shards: %q", step.Run)
		}
	}
	if !runsList {
		t.Errorf("no step of the go job runs the tests of %s", unitShardsFile)
	}
}

// unitTopLevelTests lists the Test functions of this package's files without a build
// constraint, the ones a plain go test builds.
func unitTopLevelTests(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*_test.go")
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
		t.Fatal("found no test in this package: this test checked nothing")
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

func readUnitShards(t *testing.T) []unitShardEntry {
	t.Helper()
	raw, err := os.ReadFile(unitShardsFile)
	if err != nil {
		t.Fatal(err)
	}
	var entries []unitShardEntry
	for i, line := range strings.Split(string(raw), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 3 {
			t.Fatalf("%s:%d: want shard, test and seconds separated by tabs, got %q", unitShardsFile, i+1, line)
		}
		shard, err1 := strconv.Atoi(fields[0])
		seconds, err2 := strconv.ParseFloat(fields[2], 64)
		if err1 != nil || err2 != nil {
			t.Fatalf("%s:%d: %q", unitShardsFile, i+1, line)
		}
		entries = append(entries, unitShardEntry{Shard: shard, Test: fields[1], Seconds: seconds})
	}
	return entries
}

// topLevelResult matches a top-level test's result line of go test -v, with or without the
// timestamp GitHub Actions puts in front of each line of a job's log.
var topLevelResult = regexp.MustCompile(`^(?:\S+Z )?--- (?:PASS|FAIL): (Test[^/\s]+) \(([0-9.]+)s\)\s*$`)

// writeUnitShards splits the tests by their measured time, longest first into the lightest
// shard. A test the log does not name keeps the time the list has for it, or newTestSeconds.
func writeUnitShards(t *testing.T, tests []string, logPath string) {
	t.Helper()
	seconds := map[string]float64{}
	if _, err := os.Stat(unitShardsFile); err == nil {
		for _, e := range readUnitShards(t) {
			seconds[e.Test] = e.Seconds
		}
	}
	f, err := os.Open(logPath) //nolint:gosec // G304: a log the caller names
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1<<20), 1<<24)
	measured := 0
	for scanner.Scan() {
		if m := topLevelResult.FindStringSubmatch(scanner.Text()); m != nil {
			s, err := strconv.ParseFloat(m[2], 64)
			if err != nil {
				t.Fatal(err)
			}
			seconds[m[1]] = s
			measured++
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if measured == 0 {
		t.Fatalf("%s has no top-level test result: is it a go test -v log?", logPath)
	}

	entries := make([]unitShardEntry, 0, len(tests))
	for _, name := range tests {
		s, ok := seconds[name]
		if !ok {
			s = newTestSeconds
		}
		entries = append(entries, unitShardEntry{Test: name, Seconds: s})
	}
	slices.SortFunc(entries, func(a, b unitShardEntry) int {
		return cmp.Or(cmp.Compare(b.Seconds, a.Seconds), strings.Compare(a.Test, b.Test))
	})
	load := make([]float64, unitShardCount)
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
	slices.SortFunc(entries, func(a, b unitShardEntry) int {
		return cmp.Or(cmp.Compare(a.Shard, b.Shard), strings.Compare(a.Test, b.Test))
	})

	var b strings.Builder
	b.WriteString("# The infra-unit shards of the go job in .github/workflows/ci.yml: shard, test, measured seconds.\n")
	b.WriteString("# Generated by TestEveryUnitTestRunsInExactlyOneCIShard with -update-ci-shards from a go test -v log.\n")
	for _, e := range entries {
		fmt.Fprintf(&b, "%d\t%s\t%.2f\n", e.Shard, e.Test, e.Seconds)
	}
	if err := os.WriteFile(unitShardsFile, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %s: shards measured at %.0f s", unitShardsFile, load)
}
