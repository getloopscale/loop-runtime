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

// actions/checkout with fetch-depth: 0 fetches every branch and tag of the repository with its
// history (+refs/heads/* and +refs/tags/*), hundreds of refs. In a merge group of 2026-12-27
// that fetch stalled past the checkout's 5 minute limit and dropped the group (run 52158530853),
// and on the push of c7f8610 to develop it hung in the artifacts plan until the job's 10 minute
// limit, so no image was built (run 52520226179). A job that checks out one commit takes 2 to 4
// seconds. Every workflow fetches the commit it runs on, and a job that reads history deepens it
// to what HEAD reaches (.github/actions/commit-history), never to the other branches.

var matrixValue = regexp.MustCompile(`^\$\{\{\s*matrix\.([A-Za-z0-9_-]+)\s*\}\}$`)

// A git fetch in a run step that names every branch or every tag.
var fetchesEveryRef = regexp.MustCompile(`\bfetch\b[^\n]*(--all\b|--tags\b|refs/heads/\*|refs/tags/\*)`)

// Workflows that still check out with fetch-depth 0, each with the issue that moves it.
var checkoutDepthZeroUntilFixed = map[string]string{
	// Changing it runs its own pins check, which fails while develop's pins are behind (#1907).
	"preprod-images.yml": "#1907",
}

type checkoutJob struct {
	Strategy struct {
		Matrix struct {
			// A list of entries, or an expression that builds it (fromJSON), which the test cannot resolve.
			Include any `yaml:"include"`
		} `yaml:"matrix"`
	} `yaml:"strategy"`
	Steps []ciStep `yaml:"steps"`
}

// workflowFiles returns the name of every workflow of the repository.
func workflowFiles(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(repoRoot(), ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, file := range files {
		names = append(names, filepath.Base(file))
	}
	if len(names) == 0 {
		t.Fatal("no workflow found: this test checks nothing")
	}
	return names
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
	entries, _ := job.Strategy.Matrix.Include.([]any)
	for _, entry := range entries {
		if values, ok := entry.(map[string]any); ok {
			depths = append(depths, fmt.Sprint(values[m[1]]))
		}
	}
	if len(entries) == 0 {
		depths = append(depths, value)
	}
	return depths
}

func TestNoCheckoutFetchesEveryBranch(t *testing.T) {
	checkouts := 0
	for _, workflow := range workflowFiles(t) {
		var wf struct {
			Jobs map[string]checkoutJob `yaml:"jobs"`
		}
		if err := yaml.Unmarshal([]byte(readRepoFile(t, ".github", "workflows", workflow)), &wf); err != nil {
			t.Fatalf("%s: %v", workflow, err)
		}
		for name, job := range wf.Jobs {
			for _, step := range job.Steps {
				if fetchesEveryRef.MatchString(step.Run) {
					t.Errorf("%s job %s fetches every branch or tag in a run step: fetch the refs the job reads, by name", workflow, name)
				}
				if !strings.HasPrefix(step.Uses, "actions/checkout@") {
					continue
				}
				checkouts++
				for _, depth := range checkoutDepths(step, job) {
					if _, waiting := checkoutDepthZeroUntilFixed[workflow]; depth == "0" && !waiting {
						t.Errorf("%s job %s checks out with fetch-depth 0, which fetches every branch and tag: check out depth 1 and deepen with .github/actions/commit-history", workflow, name)
					}
				}
			}
		}
	}
	if checkouts == 0 {
		t.Fatal("no checkout step found: this test checks nothing")
	}
}

// The artifacts plan compares HEAD with the head of the last green develop run, which HEAD's
// history holds, and a release tag's run reads the release tags. Each fetch is that and no more.
func TestArtifactsPlanFetchesOnlyWhatItCompares(t *testing.T) {
	jobs := ciJobs(t, "release-artifacts.yml")
	plan, ok := jobs["plan"]
	if !ok {
		t.Fatal("release-artifacts.yml has no plan job")
	}
	var history, tags bool
	for _, step := range plan.Steps {
		switch {
		case strings.HasSuffix(step.Uses, "/.github/actions/commit-history"):
			history = true
			if step.If != "${{ steps.base.outputs.base != '' }}" {
				t.Errorf("the plan deepens the history under %q: only a run with a base compares commits", step.If)
			}
			if fmt.Sprint(step.With["blobs"]) != "false" || step.With["base-branch"] != nil || step.With["since"] != nil {
				t.Errorf("the plan deepens with %v: HEAD's commits and trees, no other branch", step.With)
			}
		case strings.Contains(step.Run, " fetch "):
			tags = true
			if !strings.Contains(step.If, "startsWith(github.ref, 'refs/tags/v')") {
				t.Errorf("the plan fetches tags under %q: only a release tag's run reads them", step.If)
			}
			if !strings.Contains(step.Run, "fetch --no-tags --no-recurse-submodules --depth=1 origin '+refs/tags/v*:refs/tags/v*'") {
				t.Errorf("the plan's tag fetch is not the release tags at depth 1:\n%s", step.Run)
			}
		}
	}
	if !history || !tags {
		t.Errorf("the plan must deepen HEAD's history (%v) and fetch the release tags on a tag (%v)", history, tags)
	}
	pins, ok := jobs["preprod-pins"]
	if !ok {
		t.Fatal("release-artifacts.yml has no preprod-pins job")
	}
	deepened := false
	for _, step := range pins.Steps {
		if strings.HasSuffix(step.Uses, "/.github/actions/commit-history") {
			deepened = fmt.Sprint(step.With["blobs"]) == "false" && step.With["base-branch"] == nil
		}
	}
	if !deepened {
		t.Error("preprod-pins must deepen HEAD's history without blobs and without another branch: images.sh walks HEAD's commits")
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
