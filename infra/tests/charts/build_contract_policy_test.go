// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopScale Authors

package charts

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// buildContractPolicy renders loop-runtime-build-cwts and returns the match condition and
// the validation of loop-runtime-build-contract, and the contract label of the clone
// template.
func buildContractPolicy(t *testing.T) (match, validation, cloneContract string) {
	t.Helper()
	chart := filepath.Join(repoRoot(t), "charts", "loop-runtime-build-cwts")
	for _, doc := range strings.Split(renderChart(t, chart, "loop-runtime-build-cwts", nil), "\n---") {
		var v vapDoc
		if err := yaml.Unmarshal([]byte(doc), &v); err != nil {
			continue
		}
		if v.Kind == "ValidatingAdmissionPolicy" && v.Metadata.Name == "loop-runtime-build-contract" {
			if len(v.Spec.MatchConditions) == 1 && len(v.Spec.Validations) == 1 {
				match, validation = v.Spec.MatchConditions[0].Expression, v.Spec.Validations[0].Expression
			}
		}
		var cwt struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name   string            `yaml:"name"`
				Labels map[string]string `yaml:"labels"`
			} `yaml:"metadata"`
		}
		if yaml.Unmarshal([]byte(doc), &cwt) == nil && cwt.Kind == "ClusterWorkflowTemplate" && cwt.Metadata.Name == "loop-runtime-clone" {
			cloneContract = cwt.Metadata.Labels["runtime.getloopscale.com/build-contract"]
		}
	}
	if match == "" || validation == "" || cloneContract == "" {
		t.Fatalf("the chart renders no build-contract policy or clone contract: match %q, validation %q, clone %q", match, validation, cloneContract)
	}
	return match, validation, cloneContract
}

func workflow(labels map[string]any) map[string]any {
	return map[string]any{"metadata": map[string]any{"labels": labels}}
}

// The policy refuses a build workflow of any other contract than the templates', a build
// workflow with no contract (an API from before contracts) included, and leaves workflows
// that are not builds alone.
func TestTheBuildContractPolicyRefusesBuildsOfAnotherContract(t *testing.T) {
	match, validation, contract := buildContractPolicy(t)
	build := "runtime.getloopscale.com/build-id"
	label := "runtime.getloopscale.com/build-contract"
	for name, tc := range map[string]struct {
		labels          map[string]any
		matched, admits bool
	}{
		"a build of the templates' contract": {map[string]any{build: "b1", label: contract}, true, true},
		"a build with no contract":           {map[string]any{build: "b1"}, true, false},
		"a build of contract 1":              {map[string]any{build: "b1", label: "1"}, true, false},
		"a build of a later contract":        {map[string]any{build: "b1", label: contract + "0"}, true, false},
		"a workflow that is not a build":     {map[string]any{"app": "x"}, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			vars := map[string]any{"object": workflow(tc.labels)}
			if got := evalCEL(t, match, vars); got != tc.matched {
				t.Fatalf("matched %v, want %v", got, tc.matched)
			}
			if tc.matched {
				if got := evalCEL(t, validation, vars); got != tc.admits {
					t.Fatalf("admitted %v, want %v", got, tc.admits)
				}
			}
		})
	}
	if evalCEL(t, match, map[string]any{"object": map[string]any{"metadata": map[string]any{}}}) {
		t.Fatal("the policy matched a workflow with no labels")
	}
}

// The API labels its build workflows with the contract the chart's templates speak.
func TestTheAPISpeaksTheContractOfTheBuildTemplates(t *testing.T) {
	_, _, contract := buildContractPolicy(t)
	file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(repoRoot(t), "api", "internal", "builds", "argo", "constants.go"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var api string
	ast.Inspect(file, func(n ast.Node) bool {
		if spec, ok := n.(*ast.ValueSpec); ok && len(spec.Names) == 1 && spec.Names[0].Name == "buildContract" && len(spec.Values) == 1 {
			if lit, ok := spec.Values[0].(*ast.BasicLit); ok {
				api, _ = strconv.Unquote(lit.Value)
			}
		}
		return true
	})
	if api != contract {
		t.Fatalf("the API's buildContract is %q and the chart's templates speak %q", api, contract)
	}
}
