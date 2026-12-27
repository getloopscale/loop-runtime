// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// A draft pull request runs no job of ci.yml, and CI gate fails on it with the reason, so the
// runners go to the merge queue and a draft never shows a green it did not earn. Marking the
// pull request ready for review starts the run.

package unit

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const draftGuard = "github.event.pull_request.draft != true"

func TestCIRunsOnAPullRequestWhenItBecomesReady(t *testing.T) {
	content, err := os.ReadFile(filepath.Join(repoRoot(), ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		On struct {
			PullRequest struct {
				Types []string `yaml:"types"`
			} `yaml:"pull_request"`
		} `yaml:"on"`
	}
	if err := yaml.Unmarshal(content, &wf); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"opened", "synchronize", "reopened", "ready_for_review"} {
		if !slices.Contains(wf.On.PullRequest.Types, want) {
			t.Errorf("ci.yml does not run on pull_request %s: types %v", want, wf.On.PullRequest.Types)
		}
	}
}

func TestEveryCIJobSkipsADraftPullRequest(t *testing.T) {
	jobs := ciJobs(t, "ci.yml")
	for name, job := range jobs {
		switch name {
		case "ci-gate":
			// Reports on a draft, red (TestCIGateFailsOnADraftPullRequest).
			continue
		case "prior-verdict":
			if strings.Contains(job.If, "pull_request") || !strings.Contains(job.If, "merge_group") {
				t.Errorf("prior-verdict must not run on a pull request: if %q", job.If)
			}
			continue
		case "operator-admission":
			// Skipped with envtest-cache, which skips a draft.
			if !strings.Contains(job.If, "needs.envtest-cache.result == 'success'") {
				t.Errorf("operator-admission does not wait for a successful envtest-cache: if %q", job.If)
			}
			continue
		case "preprod-pins":
			// A reusable workflow call that needs changes, which skips a draft, with no status
			// function in its condition to run past a skipped need.
			if !slices.Contains(toStrings(job.Needs), "changes") || strings.Contains(job.If, "always()") || strings.Contains(job.If, "cancelled()") {
				t.Errorf("preprod-pins must be skipped with changes: needs %v, if %q", job.Needs, job.If)
			}
			continue
		}
		if !strings.HasPrefix(job.If, draftGuard+" && (") && job.If != draftGuard {
			t.Errorf("%s runs on a draft pull request: if %q", name, job.If)
		}
	}
}

func TestCIGateFailsOnADraftPullRequest(t *testing.T) {
	ready := map[string]string{"PINS_CHANGED": "false", "PREPROD_PINS": "skipped", "IS_DRAFT": "false"}
	if out, err := runCIGate(t, ready); err != nil {
		t.Fatalf("a ready pull request with every job green failed:\n%s", out)
	}
	draft := map[string]string{"PINS_CHANGED": "false", "PREPROD_PINS": "skipped", "IS_DRAFT": "true"}
	out, err := runCIGate(t, draft)
	if err == nil {
		t.Fatalf("CI gate passed a draft pull request:\n%s", out)
	}
	if !strings.Contains(out, "draft") {
		t.Errorf("CI gate failed a draft without saying why:\n%s", out)
	}
}
