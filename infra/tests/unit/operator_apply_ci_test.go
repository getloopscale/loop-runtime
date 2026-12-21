// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"strings"
	"testing"
)

// The kind tests of the operator apply package run on every tier and `CI gate` requires them:
// they use no secret, so neither a fork nor a path filter may skip them.

func TestCIGateRequiresTheOperatorApplyKindTests(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		wantErr bool
	}{
		{"pull request, green", map[string]string{"OPERATOR_APPLY_KIND": "success"}, false},
		{"pull request, red", map[string]string{"OPERATOR_APPLY_KIND": "failure"}, true},
		{"pull request, cancelled", map[string]string{"OPERATOR_APPLY_KIND": "cancelled"}, true},
		{"pull request, skipped", map[string]string{"OPERATOR_APPLY_KIND": "skipped"}, true},
		{"fork pull request, skipped", map[string]string{"IS_FORK": "true", "GO": "skipped", "TENANT": "skipped", "OPERATOR_APPLY_KIND": "skipped"}, true},
		{"push to develop, red", map[string]string{"IS_PR": "false", "FULL_TIER": "true", "RACE": "success", "CHANGES": "skipped", "OPERATOR_APPLY_KIND": "failure"}, true},
		{"push to develop, green", map[string]string{"IS_PR": "false", "FULL_TIER": "true", "RACE": "success", "CHANGES": "skipped", "OPERATOR_APPLY_KIND": "success"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := map[string]string{"PREPROD_PINS": "skipped"}
			for k, v := range c.env {
				env[k] = v
			}
			out, err := runCIGate(t, env)
			if (err != nil) != c.wantErr {
				t.Errorf("err = %v, want failure %v:\n%s", err, c.wantErr, out)
			}
		})
	}
}

func TestCIRunsTheOperatorApplyKindTestsOnEveryTier(t *testing.T) {
	jobs := ciJobs(t, "ci.yml")
	job, ok := jobs["operator-apply-kind"]
	if !ok {
		t.Fatal("ci.yml has no operator-apply-kind job")
	}
	if job.Uses != "./.github/workflows/operator-apply-kind.yml" {
		t.Errorf("operator-apply-kind must call operator-apply-kind.yml, calls %q", job.Uses)
	}
	if job.If != "" {
		t.Errorf("operator-apply-kind runs on every tier, but has the condition %q", job.If)
	}
	found := false
	for _, n := range toStrings(jobs["ci-gate"].Needs) {
		found = found || n == "operator-apply-kind"
	}
	if !found {
		t.Errorf("CI gate does not need operator-apply-kind: %v", jobs["ci-gate"].Needs)
	}
	if want := "${{ needs.operator-apply-kind.result }}"; jobs["ci-gate"].Steps[0].Env["OPERATOR_APPLY_KIND"] != want {
		t.Errorf("CI gate reads OPERATOR_APPLY_KIND from %q, want %q", jobs["ci-gate"].Steps[0].Env["OPERATOR_APPLY_KIND"], want)
	}
}

// The kind job runs the tests built with the kind tag against a cluster install.sh made, and
// fails as a job when they fail.
func TestOperatorApplyKindJobRunsTheKindTests(t *testing.T) {
	job, ok := ciJobs(t, "operator-apply-kind.yml")["kind"]
	if !ok {
		t.Fatal("operator-apply-kind.yml has no kind job")
	}
	if job.ContinueOnError != nil {
		t.Errorf("the kind job sets continue-on-error: %v", job.ContinueOnError)
	}
	var install, tests bool
	for _, s := range job.Steps {
		install = install || strings.Contains(s.Run, "infra/tests/kind/operator-apply/install.sh")
		if strings.Contains(s.Run, "go test -tags kind") && strings.Contains(s.Run, "./internal/apply/...") {
			tests = true
			if s.Env["KIND_NODE"] == "" {
				t.Error("the kind tests run without KIND_NODE")
			}
		}
		if strings.Contains(s.Run, "|| true") {
			t.Errorf("step %q swallows a failure with || true", s.Name)
		}
	}
	if !install || !tests {
		t.Errorf("the kind job must install the cell (%v) and run the kind tests (%v)", install, tests)
	}
}
