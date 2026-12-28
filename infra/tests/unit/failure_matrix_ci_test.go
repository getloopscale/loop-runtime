// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type gateWorkflow struct {
	Jobs map[string]gateJob `yaml:"jobs"`
}

type gateJob struct {
	Needs       gateNeeds         `yaml:"needs"`
	Permissions map[string]string `yaml:"permissions"`
	Steps       []gateStep        `yaml:"steps"`
}

// gateNeeds is a job's needs, written as one name or a list of them.
type gateNeeds []string

func (n *gateNeeds) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		*n = gateNeeds{node.Value}
		return nil
	}
	var list []string
	if err := node.Decode(&list); err != nil {
		return err
	}
	*n = list
	return nil
}

type gateStep struct {
	Run string            `yaml:"run"`
	Env map[string]string `yaml:"env"`
}

// The check that every owed proof cites an open issue reads GitHub, so the unit suite leaves
// it out and CI runs it in a job of its own. This keeps that job: it runs the tagged test with
// a token that may read issues, and CI gate requires its result.
func TestCIRunsTheFailureMatrixIssueCheckAndTheGateRequiresIt(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(), ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf gateWorkflow
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatalf("ci.yml: %v", err)
	}
	for _, problem := range matrixIssuesJobProblems(wf) {
		t.Error(problem)
	}
}

func matrixIssuesJobProblems(wf gateWorkflow) []string {
	var problems []string
	job, ok := wf.Jobs["matrix-issues"]
	if !ok {
		return []string{"ci.yml has no matrix-issues job"}
	}
	if job.Permissions["issues"] != "read" {
		problems = append(problems, "the matrix-issues job may not read issues (permissions: issues: read)")
	}
	runs := false
	for _, step := range job.Steps {
		if strings.Contains(step.Run, "-tags matrixissues") && strings.Contains(step.Run, "TestFailureMatrixOwedProofsCiteOpenIssues") {
			runs = true
			if step.Env["GH_TOKEN"] == "" {
				problems = append(problems, "the step that checks the matrix's issues has no GH_TOKEN")
			}
		}
	}
	if !runs {
		problems = append(problems, "no step of matrix-issues runs TestFailureMatrixOwedProofsCiteOpenIssues with -tags matrixissues")
	}
	gate, ok := wf.Jobs["ci-gate"]
	if !ok {
		return append(problems, "ci.yml has no ci-gate job")
	}
	if !slices.Contains(gate.Needs, "matrix-issues") {
		problems = append(problems, "ci-gate does not need matrix-issues")
	}
	checked := false
	for _, step := range gate.Steps {
		for name, value := range step.Env {
			if value == "${{ needs.matrix-issues.result }}" && strings.Contains(step.Run, "$"+name) {
				checked = true
			}
		}
	}
	if !checked {
		problems = append(problems, "no step of ci-gate reads needs.matrix-issues.result")
	}
	return problems
}

// The guard above, against workflows made to break each rule.
func TestMatrixIssuesJobProblemsRefuseEveryBrokenRule(t *testing.T) {
	good := func() gateWorkflow {
		return gateWorkflow{Jobs: map[string]gateJob{
			"matrix-issues": {Permissions: map[string]string{"contents": "read", "issues": "read"}, Steps: []gateStep{{
				Run: "go test -count=1 -tags matrixissues -run '^TestFailureMatrixOwedProofsCiteOpenIssues$' ./unit/",
				Env: map[string]string{"GH_TOKEN": "${{ github.token }}"},
			}}},
			"ci-gate": {Needs: gateNeeds{"go", "matrix-issues"}, Steps: []gateStep{{
				Run: `[ "$MATRIX_ISSUES" = success ] || bad "matrix-issues is $MATRIX_ISSUES"`,
				Env: map[string]string{"MATRIX_ISSUES": "${{ needs.matrix-issues.result }}"},
			}}},
		}}
	}
	if problems := matrixIssuesJobProblems(good()); len(problems) != 0 {
		t.Fatalf("a good workflow: %v", problems)
	}
	for name, c := range map[string]struct {
		breakIt func(*gateWorkflow)
		want    string
	}{
		"no job": {func(w *gateWorkflow) { delete(w.Jobs, "matrix-issues") }, "no matrix-issues job"},
		"no issues read": {func(w *gateWorkflow) {
			j := w.Jobs["matrix-issues"]
			j.Permissions = map[string]string{"contents": "read"}
			w.Jobs["matrix-issues"] = j
		}, "may not read issues"},
		"no tag": {func(w *gateWorkflow) {
			j := w.Jobs["matrix-issues"]
			j.Steps = []gateStep{{Run: "go test -run TestFailureMatrixOwedProofsCiteOpenIssues ./unit/", Env: j.Steps[0].Env}}
			w.Jobs["matrix-issues"] = j
		}, "no step of matrix-issues"},
		"no token": {func(w *gateWorkflow) {
			j := w.Jobs["matrix-issues"]
			j.Steps = []gateStep{{Run: j.Steps[0].Run}}
			w.Jobs["matrix-issues"] = j
		}, "no GH_TOKEN"},
		"gate does not need it": {func(w *gateWorkflow) { g := w.Jobs["ci-gate"]; g.Needs = gateNeeds{"go"}; w.Jobs["ci-gate"] = g }, "does not need matrix-issues"},
		"gate does not read it": {func(w *gateWorkflow) {
			g := w.Jobs["ci-gate"]
			g.Steps = []gateStep{{Run: "true", Env: g.Steps[0].Env}}
			w.Jobs["ci-gate"] = g
		}, "reads needs.matrix-issues.result"},
	} {
		w := good()
		c.breakIt(&w)
		problems := matrixIssuesJobProblems(w)
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, c.want) }) {
			t.Errorf("%s: problems %v, want one with %q", name, problems, c.want)
		}
	}
}

// CI gate fails unless the issue check passed, and lets it skip only where go does, on a fork.
func TestCIGateRequiresTheFailureMatrixIssueCheck(t *testing.T) {
	// The full tier requires it; a pull request into develop leaves it to the merge queue.
	full := map[string]string{"IS_PR": "false", "FULL_TIER": "true", "EVENT": "merge_group", "CHANGES": "skipped", "FORMAL": "success", "TREE_REUSED": "run", "FORMAL_REUSED": "run", "PRIOR_VERDICT": "success"}
	// A fork's pull request into main is on the full tier and receives no secret.
	fork := map[string]string{"FULL_TIER": "true", "IS_FORK": "true", "GO": "skipped", "TENANT": "skipped", "SOURCE_IMAGES": "skipped", "RACE": "skipped", "CHANGELOG_FRAGMENTS_REQUIRED": "false", "CHANGELOG_FRAGMENTS": "skipped"}
	for _, c := range []struct {
		name    string
		base    map[string]string
		result  string
		failure bool
	}{
		{"green", full, "success", false},
		{"red", full, "failure", true},
		{"cancelled", full, "cancelled", true},
		{"skipped", full, "skipped", true},
		{"skipped on a fork", fork, "skipped", false},
		{"red on a fork", fork, "failure", true},
		{"skipped on a pull request into develop", nil, "skipped", false},
		{"ran on a pull request into develop", nil, "success", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := map[string]string{"PINS_CHANGED": "false", "PREPROD_PINS": "skipped", "MATRIX_ISSUES": c.result}
			for k, v := range c.base {
				env[k] = v
			}
			out, err := runCIGate(t, env)
			if (err != nil) != c.failure {
				t.Fatalf("err = %v, want failure %v:\n%s", err, c.failure, out)
			}
		})
	}
}
