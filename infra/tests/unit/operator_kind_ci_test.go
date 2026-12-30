// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The operator guards that need real controllers run against a kind cell
// (operator-apply-kind.yml). `CI gate` requires them on a pull request that changes the
// operator, the cell install or the charts it reads, and on every push.

func TestCIGateRequiresTheOperatorKindTestsByChange(t *testing.T) {
	pr := map[string]string{"PINS_CHANGED": "false", "PREPROD_PINS": "skipped"}
	push := map[string]string{"IS_PR": "false", "FULL_TIER": "true", "RACE": "success", "CHANGES": "skipped",
		"PINS_CHANGED": "", "PREPROD_PINS": "skipped", "FORMAL_CHANGED": "", "FORMAL": "success"}
	cases := []struct {
		name    string
		base    map[string]string
		kind    map[string]string
		wantErr bool
	}{
		{"operator changed, green", pr, map[string]string{"OPERATOR_KIND_CHANGED": "true", "OPERATOR_KIND": "success"}, false},
		{"operator changed, red", pr, map[string]string{"OPERATOR_KIND_CHANGED": "true", "OPERATOR_KIND": "failure"}, true},
		{"operator changed, skipped", pr, map[string]string{"OPERATOR_KIND_CHANGED": "true", "OPERATOR_KIND": "skipped"}, true},
		{"operator changed, cancelled", pr, map[string]string{"OPERATOR_KIND_CHANGED": "true", "OPERATOR_KIND": "cancelled"}, true},
		{"operator changed, missing", pr, map[string]string{"OPERATOR_KIND_CHANGED": "true", "OPERATOR_KIND": ""}, true},
		{"operator unchanged, skipped", pr, map[string]string{"OPERATOR_KIND_CHANGED": "false", "OPERATOR_KIND": "skipped"}, false},
		{"operator unchanged, ran red", pr, map[string]string{"OPERATOR_KIND_CHANGED": "false", "OPERATOR_KIND": "failure"}, true},
		{"no classification, skipped", pr, map[string]string{"OPERATOR_KIND_CHANGED": "", "OPERATOR_KIND": "skipped"}, true},
		{"push, green", push, map[string]string{"OPERATOR_KIND": "success"}, false},
		{"push, red", push, map[string]string{"OPERATOR_KIND": "failure"}, true},
		{"push, skipped", push, map[string]string{"OPERATOR_KIND": "skipped"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := map[string]string{"FORMAL_CHANGED": "false", "FORMAL": "skipped"}
			for k, v := range c.base {
				env[k] = v
			}
			for k, v := range c.kind {
				env[k] = v
			}
			out, err := runCIGate(t, env)
			if (err != nil) != c.wantErr {
				t.Errorf("err = %v, want failure %v:\n%s", err, c.wantErr, out)
			}
		})
	}
}

func TestCIRunsTheOperatorKindTestsWhenAPullRequestChangesWhatTheyCover(t *testing.T) {
	jobs := ciJobs(t, "ci.yml")
	var filters string
	for _, step := range jobs["changes"].Steps {
		if f, ok := step.With["filters"].(string); ok {
			filters = f
		}
	}
	var parsed map[string][]string
	if err := yaml.Unmarshal([]byte(filters), &parsed); err != nil {
		t.Fatalf("the changes filters are not YAML: %v", err)
	}
	for _, path := range []string{"operators/**", "infra/tests/kind/operator-apply/**", "infra/tests/kind/spread/**", ".github/workflows/operator-apply-kind.yml",
		"infra/helm/cert-manager/**", "infra/helm/traefik/**", "infra/helm/traefik-crds/**", "infra/helm/argo-rollouts/**",
		"infra/helm/keda/**", "infra/helm/keda-crds/**", "infra/helm/keda-http-addon-crds/**", "infra/helm/keda-http-addon/**",
		"infra/staging/keda-http-addon-crd-check.sh",
		"infra/helmfile/cell.helmfile.yaml.gotmpl", "infra/helmfile/environments/preprod.charts.lock",
		"taskfiles/staging.yml", "infra/tools/tools.lock", "infra/tools/install-tools.sh", ".github/actions/setup-go-cached/**"} {
		found := false
		for _, p := range parsed["operator_kind"] {
			found = found || p == path
		}
		if !found {
			t.Errorf("the operator_kind filter does not list %s: %v", path, parsed["operator_kind"])
		}
	}
	if jobs["changes"].Outputs["operator_kind"] == "" {
		t.Error("the changes job has no operator_kind output")
	}
	job, ok := jobs["operator-kind"]
	if !ok {
		t.Fatal("ci.yml has no operator-kind job")
	}
	if job.Uses != "./.github/workflows/operator-apply-kind.yml" || !strings.Contains(job.If, "needs.changes.outputs.operator_kind == 'true'") {
		t.Errorf("operator-kind must call operator-apply-kind.yml when what it covers changed; uses %q, if %q", job.Uses, job.If)
	}
	if !regexp.MustCompile(`\boperator-kind\b`).MatchString(strings.Join(toStrings(jobs["ci-gate"].Needs), " ")) {
		t.Errorf("CI gate does not need operator-kind: %v", jobs["ci-gate"].Needs)
	}
}
