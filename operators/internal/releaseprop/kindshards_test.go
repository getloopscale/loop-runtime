// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseprop

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// kindWorkflow runs the kind tests of operators/internal/kindtest in shards.
const kindWorkflow = "../../../.github/workflows/operator-apply-kind.yml"

// kindTests are the top-level tests of operators/internal/kindtest.
func kindTests(t *testing.T) map[string]bool {
	t.Helper()
	files, err := filepath.Glob("../kindtest/*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	tests := map[string]bool{}
	for _, file := range files {
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "Test") {
				tests[fn.Name.Name] = true
			}
		}
	}
	if len(tests) == 0 {
		t.Fatal("found no test in operators/internal/kindtest")
	}
	return tests
}

// The kind job runs in two cells: `sequences` runs the tests one pattern names and `cell`
// skips exactly those, so every kind test runs once. A pattern naming a test that no longer
// exists would leave the sequences shard green with nothing run.
func TestKindShardsSplitTheTestsOnce(t *testing.T) {
	raw, err := os.ReadFile(kindWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]struct {
			Strategy struct {
				Matrix struct {
					Include []struct {
						Shard, Run, Skip, Timeout string
					} `json:"include"`
				} `json:"matrix"`
			} `json:"strategy"`
		} `json:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatal(err)
	}
	shards := wf.Jobs["kind"].Strategy.Matrix.Include
	if len(shards) != 2 {
		t.Fatalf("the kind job has %d shards, want cell and sequences: %+v", len(shards), shards)
	}
	byName := map[string]int{}
	for i, s := range shards {
		byName[strings.ToLower(s.Shard)] = i
		if s.Timeout == "" {
			t.Errorf("shard %s has no go test timeout", s.Shard)
		}
	}
	cell, seq := shards[byName["cell"]], shards[byName["sequences"]]
	if cell.Shard != "cell" || seq.Shard != "sequences" || cell.Run != "" || seq.Skip != "" || cell.Skip == "" || cell.Skip != seq.Run {
		t.Fatalf("want cell to skip exactly what sequences runs, got %+v", shards)
	}
	m := regexp.MustCompile(`^\^\(([A-Za-z0-9_|]+)\)\$$`).FindStringSubmatch(seq.Run)
	if m == nil {
		t.Fatalf("the sequences pattern %q is not ^(TestA|TestB)$", seq.Run)
	}
	tests := kindTests(t)
	for _, name := range strings.Split(m[1], "|") {
		if !tests[name] {
			t.Errorf("the sequences shard names %s, which is no test of operators/internal/kindtest", name)
		}
	}
}
