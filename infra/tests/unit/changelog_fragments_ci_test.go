// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"strings"
	"testing"
)

// The changelog check runs on every pull request into develop, the branch the merge queue
// serves, and `CI gate` requires it there and nowhere else.

func TestCIGateRequiresTheChangelogCheckOnPullRequestsIntoDevelop(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		wantErr bool
	}{
		{"into develop, check green", map[string]string{"PREPROD_PINS": "skipped", "CHANGELOG_FRAGMENTS_REQUIRED": "true", "CHANGELOG_FRAGMENTS": "success"}, false},
		{"into develop, check red", map[string]string{"PREPROD_PINS": "skipped", "CHANGELOG_FRAGMENTS_REQUIRED": "true", "CHANGELOG_FRAGMENTS": "failure"}, true},
		{"into develop, check skipped", map[string]string{"PREPROD_PINS": "skipped", "CHANGELOG_FRAGMENTS_REQUIRED": "true", "CHANGELOG_FRAGMENTS": "skipped"}, true},
		{"into develop, check cancelled", map[string]string{"PREPROD_PINS": "skipped", "CHANGELOG_FRAGMENTS_REQUIRED": "true", "CHANGELOG_FRAGMENTS": "cancelled"}, true},
		{"into main, check skipped", map[string]string{"PREPROD_PINS": "skipped", "FULL_TIER": "true", "RACE": "success", "CHANGELOG_FRAGMENTS_REQUIRED": "false", "CHANGELOG_FRAGMENTS": "skipped"}, false},
		{"into main, check ran", map[string]string{"PREPROD_PINS": "skipped", "FULL_TIER": "true", "RACE": "success", "CHANGELOG_FRAGMENTS_REQUIRED": "false", "CHANGELOG_FRAGMENTS": "success"}, true},
		{"a push to develop, check skipped", map[string]string{"IS_PR": "false", "FULL_TIER": "true", "RACE": "success", "CHANGES": "skipped", "PINS_CHANGED": "", "PREPROD_PINS": "skipped", "FORMAL": "success", "FORMAL_CHANGED": "", "CHANGELOG_FRAGMENTS_REQUIRED": "false", "CHANGELOG_FRAGMENTS": "skipped"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := runCIGate(t, c.env)
			if (err != nil) != c.wantErr {
				t.Errorf("err = %v, want failure %v:\n%s", err, c.wantErr, out)
			}
		})
	}
}

func TestCIRunsTheChangelogCheckOnTheMergeOfThePullRequest(t *testing.T) {
	jobs := ciJobs(t, "ci.yml")
	job, ok := jobs["changelog-fragments"]
	if !ok {
		t.Fatal("ci.yml has no changelog-fragments job")
	}
	if job.If != "github.event.pull_request.draft != true && (github.event_name == 'pull_request' && github.base_ref == 'develop')" {
		t.Errorf("changelog-fragments runs if %q, want only on a ready pull request into develop", job.If)
	}
	gate := jobs["ci-gate"]
	needed := false
	if needs, ok := gate.Needs.([]any); ok {
		for _, n := range needs {
			needed = needed || n == "changelog-fragments"
		}
	}
	if !needed {
		t.Errorf("CI gate does not need changelog-fragments: %v", gate.Needs)
	}
	if got := gate.Steps[0].Env["CHANGELOG_FRAGMENTS"]; got != "${{ needs.changelog-fragments.result }}" {
		t.Errorf("CI gate reads CHANGELOG_FRAGMENTS from %q", got)
	}
	if got := gate.Steps[0].Env["CHANGELOG_FRAGMENTS_REQUIRED"]; got != "${{ github.event_name == 'pull_request' && github.base_ref == 'develop' }}" {
		t.Errorf("CI gate reads CHANGELOG_FRAGMENTS_REQUIRED from %q, want the same condition the job runs on", got)
	}
	// The pull request's change is the merge commit against its first parent, the base the
	// merge was computed on, so the checkout needs both.
	var checkout, run *ciStep
	for i := range job.Steps {
		step := &job.Steps[i]
		if strings.HasPrefix(step.Uses, "actions/checkout@") {
			checkout = step
		}
		if strings.Contains(step.Run, "changelog_fragments.py") {
			run = step
		}
	}
	if checkout == nil || run == nil {
		t.Fatalf("changelog-fragments has no checkout or no step that runs the script: %+v", job.Steps)
	}
	if depth, _ := checkout.With["fetch-depth"].(int); depth != 2 {
		t.Errorf("the checkout fetches depth %v, want 2: the merge commit and its parents", checkout.With["fetch-depth"])
	}
	if !strings.Contains(run.Run, "changelog_fragments.py check HEAD^1") {
		t.Errorf("the step does not check the merge against its first parent:\n%s", run.Run)
	}
}
