// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The delivery protocol models (#1064) are required by `CI gate`: the quick profile on a
// pull request that changes them and on every push, nothing on a pull request that does not.
// The deep profile runs by hand, outside CI.

func TestCIGateRequiresTheFormalModelsByChange(t *testing.T) {
	pr := map[string]string{"PINS_CHANGED": "false", "PREPROD_PINS": "skipped"}
	push := map[string]string{"IS_PR": "false", "FULL_TIER": "true", "RACE": "success", "CHANGES": "skipped",
		"PINS_CHANGED": "", "PREPROD_PINS": "skipped", "FORMAL_CHANGED": ""}
	cases := []struct {
		name    string
		base    map[string]string
		formal  map[string]string
		wantErr bool
	}{
		{"models changed, green", pr, map[string]string{"FORMAL_CHANGED": "true", "FORMAL": "success"}, false},
		{"models changed, red", pr, map[string]string{"FORMAL_CHANGED": "true", "FORMAL": "failure"}, true},
		{"models changed, skipped", pr, map[string]string{"FORMAL_CHANGED": "true", "FORMAL": "skipped"}, true},
		{"models changed, cancelled", pr, map[string]string{"FORMAL_CHANGED": "true", "FORMAL": "cancelled"}, true},
		{"models changed, missing", pr, map[string]string{"FORMAL_CHANGED": "true", "FORMAL": ""}, true},
		{"models unchanged, skipped", pr, map[string]string{"FORMAL_CHANGED": "false", "FORMAL": "skipped"}, false},
		{"models unchanged, ran red", pr, map[string]string{"FORMAL_CHANGED": "false", "FORMAL": "failure"}, true},
		{"push, green", push, map[string]string{"FORMAL": "success"}, false},
		{"push, red", push, map[string]string{"FORMAL": "failure"}, true},
		{"push, skipped", push, map[string]string{"FORMAL": "skipped"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := map[string]string{}
			for k, v := range c.base {
				env[k] = v
			}
			for k, v := range c.formal {
				env[k] = v
			}
			out, err := runCIGate(t, env)
			if (err != nil) != c.wantErr {
				t.Errorf("err = %v, want failure %v:\n%s", err, c.wantErr, out)
			}
		})
	}
}

func TestCIRunsTheFormalModelsWhenAPullRequestChangesThem(t *testing.T) {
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
	for _, path := range []string{"formal/**", ".github/workflows/formal.yml"} {
		found := false
		for _, p := range parsed["formal"] {
			found = found || p == path
		}
		if !found {
			t.Errorf("the formal filter does not list %s: %v", path, parsed["formal"])
		}
	}
	if jobs["changes"].Outputs["formal"] == "" {
		t.Error("the changes job has no formal output")
	}
	job, ok := jobs["formal-models"]
	if !ok {
		t.Fatal("ci.yml has no formal-models job")
	}
	if job.Uses != "./.github/workflows/formal.yml" || !strings.Contains(job.If, "needs.changes.outputs.formal == 'true'") {
		t.Errorf("formal-models must call formal.yml when the models changed; uses %q, if %q", job.Uses, job.If)
	}
	if !regexp.MustCompile(`\bformal-models\b`).MatchString(strings.Join(toStrings(jobs["ci-gate"].Needs), " ")) {
		t.Errorf("CI gate does not need formal-models: %v", jobs["ci-gate"].Needs)
	}
}
