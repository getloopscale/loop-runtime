// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseprop

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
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

// The kind job runs in cells: `sequences` runs the tests one pattern names, and every
// `cell-<part>` shard skips exactly those and runs its part of the others
// (infra/tests/kind/operator-apply/part-pattern.sh), so every kind test runs once. A pattern
// naming a test that no longer exists would leave the sequences shard green with nothing run,
// and a missing part would leave its tests unrun.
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
						Part, Parts               *int
					} `json:"include"`
				} `json:"matrix"`
			} `json:"strategy"`
		} `json:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatal(err)
	}
	shards := wf.Jobs["kind"].Strategy.Matrix.Include
	var seq *struct {
		Shard, Run, Skip, Timeout string
		Part, Parts               *int
	}
	parts := map[int]bool{}
	count := -1
	var skips []string
	for i := range shards {
		s := &shards[i]
		if s.Timeout == "" {
			t.Errorf("shard %s has no go test timeout", s.Shard)
		}
		if s.Shard == "sequences" {
			seq = s
			continue
		}
		if s.Part == nil || s.Parts == nil || s.Run != "" || s.Skip == "" || s.Shard != fmt.Sprintf("cell-%d", *s.Part) {
			t.Fatalf("a cell shard must be cell-<part> with part, parts and skip and no run, got %+v", *s)
		}
		if count != -1 && *s.Parts != count {
			t.Errorf("the cell shards disagree on parts: %d and %d", count, *s.Parts)
		}
		count = *s.Parts
		parts[*s.Part] = true
		skips = append(skips, s.Skip)
	}
	if seq == nil || seq.Skip != "" {
		t.Fatalf("want a sequences shard that skips nothing, got %+v", shards)
	}
	if count < 1 || len(parts) != count {
		t.Fatalf("want cell parts 0 to parts-1, got %v of %d", parts, count)
	}
	for p := 0; p < count; p++ {
		if !parts[p] {
			t.Errorf("no cell shard runs part %d of %d", p, count)
		}
	}
	for _, skip := range skips {
		if skip != seq.Run {
			t.Fatalf("want every cell shard to skip exactly what sequences runs, got %q and %q", skip, seq.Run)
		}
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
	// The parts the workflow's pattern script picks cover every other test once.
	seen := map[string]int{}
	for p := 0; p < count; p++ {
		var names strings.Builder
		for name := range tests {
			names.WriteString(name + "\n")
		}
		cmd := exec.Command("bash", "../../../infra/tests/kind/operator-apply/part-pattern.sh", fmt.Sprint(p), fmt.Sprint(count), seq.Run)
		cmd.Stdin = strings.NewReader(names.String())
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("part-pattern.sh %d %d: %v", p, count, err)
		}
		pm := regexp.MustCompile(`^\^\(([A-Za-z0-9_|]+)\)\$$`).FindStringSubmatch(strings.TrimSpace(string(out)))
		if pm == nil {
			t.Fatalf("part %d: %q is not ^(TestA|TestB)$", p, out)
		}
		for _, name := range strings.Split(pm[1], "|") {
			seen[name]++
		}
	}
	sequences := map[string]bool{}
	for _, name := range strings.Split(m[1], "|") {
		sequences[name] = true
	}
	for name := range tests {
		want := 1
		switch {
		case name == "TestMain" || sequences[name]:
			want = 0
		case name == "TestMutationsAreCaught":
			want = count // each part runs its share of the mutants
		}
		if seen[name] != want {
			t.Errorf("%s runs in %d cell parts, want %d", name, seen[name], want)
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
