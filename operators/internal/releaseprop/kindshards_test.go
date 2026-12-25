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

// The kind job runs in several cells: each shard but `cell` runs the tests its pattern names,
// and `cell` skips exactly the union of those, so every kind test runs once. A pattern naming
// a test that no longer exists would leave its shard green with nothing run.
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
						Shard, Run, Skip, Timeout, Minutes string
					} `json:"include"`
				} `json:"matrix"`
			} `json:"strategy"`
		} `json:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatal(err)
	}
	shards := wf.Jobs["kind"].Strategy.Matrix.Include
	if len(shards) < 2 {
		t.Fatalf("the kind job has %d shards, want cell and at least one other: %+v", len(shards), shards)
	}
	names := func(pattern string) []string {
		m := regexp.MustCompile(`^\^\(([A-Za-z0-9_|]+)\)\$$`).FindStringSubmatch(pattern)
		if m == nil {
			t.Fatalf("the pattern %q is not ^(TestA|TestB)$", pattern)
		}
		return strings.Split(m[1], "|")
	}
	tests := kindTests(t)
	var cellSkip string
	ran := map[string]string{}
	for _, s := range shards {
		if s.Timeout == "" || s.Minutes == "" {
			t.Errorf("shard %s has no go test timeout or no job minutes", s.Shard)
		}
		if s.Shard == "cell" {
			if s.Run != "" || s.Skip == "" {
				t.Errorf("cell runs %q and skips %q, want no run pattern and a skip pattern", s.Run, s.Skip)
			}
			cellSkip = s.Skip
			continue
		}
		if s.Skip != "" || s.Run == "" {
			t.Errorf("shard %s runs %q and skips %q, want a run pattern and no skip pattern", s.Shard, s.Run, s.Skip)
			continue
		}
		for _, name := range names(s.Run) {
			if !tests[name] {
				t.Errorf("the %s shard names %s, which is no test of operators/internal/kindtest", s.Shard, name)
			}
			if other, ok := ran[name]; ok {
				t.Errorf("%s runs in both the %s and the %s shards", name, other, s.Shard)
			}
			ran[name] = s.Shard
		}
	}
	if cellSkip == "" {
		t.Fatalf("the kind job has no cell shard: %+v", shards)
	}
	skipped := names(cellSkip)
	if len(skipped) != len(ran) {
		t.Errorf("cell skips %v, want exactly the tests the other shards run: %v", skipped, ran)
	}
	for _, name := range skipped {
		if _, ok := ran[name]; !ok {
			t.Errorf("cell skips %s, which no other shard runs", name)
		}
	}
}

// nightlyWorkflow runs the long run of the release sequence property every night.
const nightlyWorkflow = "../../../.github/workflows/release-sequences-nightly.yml"

// A long run of the release sequence property is the kind job with more seeds: dispatched
// (operator-apply-kind.yml) or every night (release-sequences-nightly.yml calls it). The guard
// step hands the test the seed knobs under the names it reads, so a rename on either side cannot
// leave a long run with CI's two seeds.
func TestTheLongRunHandsTheSeedKnobsToTheTest(t *testing.T) {
	type inputs struct {
		Inputs map[string]any `json:"inputs"`
	}
	var kind struct {
		On struct {
			WorkflowCall     inputs `json:"workflow_call"`
			WorkflowDispatch inputs `json:"workflow_dispatch"`
		} `json:"on"`
		Jobs map[string]struct {
			Steps []struct {
				Name string            `json:"name"`
				Env  map[string]string `json:"env"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	readWorkflow(t, kindWorkflow, &kind)
	knobs := []string{"sequences", "first_seed", "seed"}
	for _, in := range knobs {
		if _, ok := kind.On.WorkflowDispatch.Inputs[in]; !ok {
			t.Errorf("operator-apply-kind.yml: workflow_dispatch has no input %q", in)
		}
		if _, ok := kind.On.WorkflowCall.Inputs[in]; !ok {
			t.Errorf("operator-apply-kind.yml: workflow_call has no input %q", in)
		}
	}
	var env map[string]string
	for _, s := range kind.Jobs["kind"].Steps {
		if s.Name == "Guards against the cell" {
			env = s.Env
		}
	}
	if env == nil {
		t.Fatal(`the kind job has no step "Guards against the cell"`)
	}
	for name, input := range map[string]string{SequencesEnv: "sequences", FirstSeedEnv: "first_seed", SeedEnv: "seed"} {
		v, ok := env[name]
		if !ok {
			t.Errorf("the guard step does not set %s, the name the test reads", name)
			continue
		}
		if !strings.Contains(v, "inputs."+input) {
			t.Errorf("the guard step sets %s=%q, which does not come from the input %q", name, v, input)
		}
	}

	var nightly struct {
		On struct {
			Schedule []map[string]string `json:"schedule"`
		} `json:"on"`
		Jobs map[string]struct {
			Uses string            `json:"uses"`
			With map[string]string `json:"with"`
		} `json:"jobs"`
	}
	readWorkflow(t, nightlyWorkflow, &nightly)
	if len(nightly.On.Schedule) == 0 {
		t.Error("release-sequences-nightly.yml has no schedule")
	}
	called := false
	for _, j := range nightly.Jobs {
		if j.Uses == "./.github/workflows/operator-apply-kind.yml" {
			called = true
			if j.With["sequences"] == "" {
				t.Error("release-sequences-nightly.yml calls the kind job without more sequences than CI's")
			}
		}
	}
	if !called {
		t.Error("release-sequences-nightly.yml does not call operator-apply-kind.yml")
	}
}

// readWorkflow decodes a workflow file, with its top-level key on read as the string "on".
func readWorkflow(t *testing.T, path string, into any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// YAML 1.1 reads a bare on as true; quoted, it stays the key GitHub reads.
	raw = regexp.MustCompile(`(?m)^on:`).ReplaceAll(raw, []byte(`"on":`))
	if err := yaml.Unmarshal(raw, into); err != nil {
		t.Fatal(err)
	}
}
