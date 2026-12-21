// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The delivery protocol models (#1064) are required by `CI gate`: both profiles on a pull
// request that changes them, neither on one that does not, the quick one on a push.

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
		{"models changed, both green", pr, map[string]string{"FORMAL_CHANGED": "true", "FORMAL": "success", "FORMAL_DEEP": "success"}, false},
		{"models changed, quick red", pr, map[string]string{"FORMAL_CHANGED": "true", "FORMAL": "failure", "FORMAL_DEEP": "success"}, true},
		{"models changed, deep skipped", pr, map[string]string{"FORMAL_CHANGED": "true", "FORMAL": "success", "FORMAL_DEEP": "skipped"}, true},
		{"models changed, deep cancelled", pr, map[string]string{"FORMAL_CHANGED": "true", "FORMAL": "success", "FORMAL_DEEP": "cancelled"}, true},
		{"models changed, deep missing", pr, map[string]string{"FORMAL_CHANGED": "true", "FORMAL": "success", "FORMAL_DEEP": ""}, true},
		{"models unchanged, both skipped", pr, map[string]string{"FORMAL_CHANGED": "false", "FORMAL": "skipped", "FORMAL_DEEP": "skipped"}, false},
		{"models unchanged, quick ran red", pr, map[string]string{"FORMAL_CHANGED": "false", "FORMAL": "failure", "FORMAL_DEEP": "skipped"}, true},
		{"push, quick green", push, map[string]string{"FORMAL": "success", "FORMAL_DEEP": "skipped"}, false},
		{"push, quick red", push, map[string]string{"FORMAL": "failure", "FORMAL_DEEP": "skipped"}, true},
		{"push, quick skipped", push, map[string]string{"FORMAL": "skipped", "FORMAL_DEEP": "skipped"}, true},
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

func TestCIRunsBothFormalProfilesWhenAPullRequestChangesTheModels(t *testing.T) {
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
	for name, profile := range map[string]string{"formal-models": "quick", "formal-models-deep": "deep"} {
		job, ok := jobs[name]
		if !ok {
			t.Fatalf("ci.yml has no %s job", name)
		}
		if job.Uses != "./.github/workflows/formal.yml" || !strings.Contains(job.If, "needs.changes.outputs.formal == 'true'") {
			t.Errorf("%s must call formal.yml when the models changed; uses %q, if %q", name, job.Uses, job.If)
		}
		if !regexp.MustCompile(`\b` + name + `\b`).MatchString(strings.Join(toStrings(jobs["ci-gate"].Needs), " ")) {
			t.Errorf("CI gate does not need %s: %v", name, jobs["ci-gate"].Needs)
		}
		if job.With["profile"] != profile {
			t.Errorf("%s must run the %s profile, not %v", name, profile, job.With["profile"])
		}
	}
}
