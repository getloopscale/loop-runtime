// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// actions/checkout with fetch-depth: 0 fetches every branch of the repository with its history
// (+refs/heads/*), hundreds of them. In a merge group of 2026-12-27 that fetch stalled past the
// checkout's 5 minute limit and dropped the group (run 52158530853), while the jobs that check
// out one commit took 2 to 4 seconds. A workflow the merge queue runs fetches the commit under
// test, and a job that reads history deepens it to what HEAD reaches
// (.github/actions/commit-history), never to the other branches.

var matrixValue = regexp.MustCompile(`^\$\{\{\s*matrix\.([A-Za-z0-9_-]+)\s*\}\}$`)

type checkoutJob struct {
	Strategy struct {
		Matrix struct {
			Include []map[string]any `yaml:"include"`
		} `yaml:"matrix"`
	} `yaml:"strategy"`
	Steps []ciStep `yaml:"steps"`
}

// Workflows ci.yml calls that a merge group does not run, and why.
var notInTheMergeQueue = map[string]string{
	"preprod-images.yml": "called only on a pull request that changes the preprod pins, and it walks develop's commits",
}

// mergeQueueWorkflows returns ci.yml and the workflows it calls that a merge group runs.
func mergeQueueWorkflows(t *testing.T) []string {
	t.Helper()
	workflows := []string{"ci.yml"}
	for _, job := range ciJobs(t, "ci.yml") {
		if !strings.HasPrefix(job.Uses, "./.github/workflows/") {
			continue
		}
		called := filepath.Base(job.Uses)
		if _, skip := notInTheMergeQueue[called]; !skip {
			workflows = append(workflows, called)
			continue
		}
		if !strings.HasPrefix(job.If, "github.event_name == 'pull_request' && ") {
			t.Errorf("ci.yml calls %s under %q, which a merge group can meet: its checkouts are checked like the others' once it leaves notInTheMergeQueue", called, job.If)
		}
	}
	return workflows
}

// checkoutDepths returns each fetch-depth a checkout step of the job resolves to, a matrix
// value once per matrix entry. Absent means actions/checkout's default, 1.
func checkoutDepths(step ciStep, job checkoutJob) []string {
	raw, ok := step.With["fetch-depth"]
	if !ok {
		return []string{"1"}
	}
	value := fmt.Sprint(raw)
	m := matrixValue.FindStringSubmatch(value)
	if m == nil {
		return []string{value}
	}
	var depths []string
	for _, entry := range job.Strategy.Matrix.Include {
		depths = append(depths, fmt.Sprint(entry[m[1]]))
	}
	return depths
}

func TestNoMergeQueueCheckoutFetchesEveryBranch(t *testing.T) {
	checkouts := 0
	for _, workflow := range mergeQueueWorkflows(t) {
		var wf struct {
			Jobs map[string]checkoutJob `yaml:"jobs"`
		}
		if err := yaml.Unmarshal([]byte(readRepoFile(t, ".github", "workflows", workflow)), &wf); err != nil {
			t.Fatalf("%s: %v", workflow, err)
		}
		for name, job := range wf.Jobs {
			for _, step := range job.Steps {
				if !strings.HasPrefix(step.Uses, "actions/checkout@") {
					continue
				}
				checkouts++
				for _, depth := range checkoutDepths(step, job) {
					if depth == "0" {
						t.Errorf("%s job %s checks out with fetch-depth 0, which fetches every branch: check out depth 1 and deepen with .github/actions/commit-history", workflow, name)
					}
				}
			}
		}
	}
	if checkouts == 0 {
		t.Fatal("no checkout step found: this test checks nothing")
	}
}

func TestCommitHistoryFetchesOnlyWhatHeadReaches(t *testing.T) {
	steps := usesSteps(t)["action commit-history"]
	if len(steps) != 1 {
		t.Fatalf("the commit-history action has %d steps, want 1", len(steps))
	}
	run := steps[0].Run
	if !strings.Contains(run, `fetch --no-tags --no-recurse-submodules "$@"`) ||
		!strings.Contains(run, `fetch "${filter[@]}" --unshallow origin "${refs[@]}"`) {
		t.Errorf("the action does not deepen by the SHA of HEAD:\n%s", run)
	}
	// The pass after a base deepens HEAD alone, by depth, and nothing else.
	if strings.Count(run, `fetch --depth="${depth}" origin "${head}"`) != 2 {
		t.Errorf("the pass after a base fetches something other than HEAD's commits:\n%s", run)
	}
	if n := strings.Count(run, "fetch "); n != 4 {
		t.Errorf("the action has %d fetch commands, want the function, the two depth fetches and the unshallow one:\n%s", n, run)
	}
	// HEAD, and the one base branch a caller names: no wildcard, no --all.
	if strings.Count(run, "refs/heads/") != 1 || !strings.Contains(run, `"+refs/heads/${BASE_BRANCH}:refs/remotes/origin/${BASE_BRANCH}"`) ||
		strings.Contains(run, "refs/heads/*") || strings.Contains(run, "--all") {
		t.Errorf("the action fetches more than HEAD and the named base branch:\n%s", run)
	}
}
