// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// ci.yml does not run a job twice for inputs whose result is already known
// (.github/scripts/ci_prior_verdict.py): a push to develop lands the commit its merge group
// verified, and a merge group that does not touch the formal models proves what develop's head
// proved. These tests run the script against a fake GitHub API, and the gate and the job
// conditions of the live ci.yml.

package unit

import (
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// verdictAPI serves the endpoints the script reads: commits and trees by content, the runs of
// ci.yml by head SHA, their jobs and the branches.
type verdictAPI struct {
	commits  map[string]string            // commit SHA -> root tree id
	trees    map[string]map[string]string // tree id -> entry name -> id
	blobs    map[string]string            // blob id -> content
	runs     map[string][]map[string]any  // head SHA -> runs of ci.yml
	jobs     map[string][]map[string]any  // run id -> jobs
	branches map[string]string            // branch -> head SHA
	broken   bool                         // every request answers 500
}

func newVerdictAPI() *verdictAPI {
	return &verdictAPI{commits: map[string]string{}, trees: map[string]map[string]string{}, blobs: map[string]string{},
		runs: map[string][]map[string]any{}, jobs: map[string][]map[string]any{}, branches: map[string]string{}}
}

func objectID(parts ...string) string {
	sum := sha1.Sum([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// tree stores the files (path -> content) as nested trees and returns the root's id.
func (g *verdictAPI) tree(files map[string]string) string {
	entries := map[string]string{}
	dirs := map[string]map[string]string{}
	for path, content := range files {
		name, rest, nested := strings.Cut(path, "/")
		if !nested {
			entries[name] = objectID("blob", content)
			g.blobs[entries[name]] = content
			continue
		}
		if dirs[name] == nil {
			dirs[name] = map[string]string{}
		}
		dirs[name][rest] = content
	}
	for name, sub := range dirs {
		entries[name] = g.tree(sub)
	}
	names := make([]string, 0, len(entries))
	for name, id := range entries {
		names = append(names, name+"="+id)
	}
	sort.Strings(names)
	id := objectID(append([]string{"tree"}, names...)...)
	g.trees[id] = entries
	return id
}

func (g *verdictAPI) commit(files map[string]string) string {
	root := g.tree(files)
	sha := objectID("commit", root, fmt.Sprint(len(g.commits)))
	g.commits[sha] = root
	return sha
}

// run records a run of ci.yml at sha whose CI gate ended with the given conclusion.
func (g *verdictAPI) run(id, sha, event, gate string) {
	g.runs[sha] = append(g.runs[sha], map[string]any{"id": json.Number(id), "head_sha": sha, "event": event,
		"html_url": "https://github.test/runs/" + id})
	g.jobs[id] = []map[string]any{{"name": "go (build)", "conclusion": "success"}, {"name": "CI gate", "conclusion": gate}}
}

func (g *verdictAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if g.broken {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/repos/getloopscale/loop-runtime/")
	write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	page := r.URL.Query().Get("page")
	switch {
	case path == "actions/workflows/ci.yml/runs":
		runs := []map[string]any{}
		if page == "1" {
			runs = append(runs, g.runs[r.URL.Query().Get("head_sha")]...)
		}
		write(map[string]any{"workflow_runs": runs})
	case strings.HasPrefix(path, "actions/runs/") && strings.HasSuffix(path, "/jobs"):
		jobs := []map[string]any{}
		if page == "1" {
			jobs = g.jobs[strings.TrimSuffix(strings.TrimPrefix(path, "actions/runs/"), "/jobs")]
		}
		write(map[string]any{"jobs": jobs})
	case strings.HasPrefix(path, "branches/"):
		sha, ok := g.branches[strings.TrimPrefix(path, "branches/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		write(map[string]any{"commit": map[string]any{"sha": sha}})
	case strings.HasPrefix(path, "git/commits/"):
		root, ok := g.commits[strings.TrimPrefix(path, "git/commits/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		write(map[string]any{"tree": map[string]any{"sha": root}})
	case strings.HasPrefix(path, "git/blobs/"):
		content, ok := g.blobs[strings.TrimPrefix(path, "git/blobs/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		write(map[string]any{"content": base64.StdEncoding.EncodeToString([]byte(content)), "encoding": "base64"})
	case strings.HasPrefix(path, "git/trees/"):
		entries, ok := g.trees[strings.TrimPrefix(path, "git/trees/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		list := []map[string]string{}
		for name, id := range entries {
			list = append(list, map[string]string{"path": name, "sha": id})
		}
		write(map[string]any{"tree": list})
	default:
		http.NotFound(w, r)
	}
}

// priorVerdict runs the script against the fake and returns its outputs and its stderr.
func priorVerdict(t *testing.T, g *verdictAPI, head, candidates, ownRun string) (map[string]string, string) {
	t.Helper()
	server := httptest.NewServer(g)
	defer server.Close()
	cmd := exec.Command("python3", filepath.Join(repoRoot(), ".github", "scripts", "ci_prior_verdict.py"))
	cmd.Env = append(os.Environ(), "GITHUB_API_URL="+server.URL, "GITHUB_REPOSITORY=getloopscale/loop-runtime",
		"GITHUB_TOKEN=test", "GITHUB_RUN_ID="+ownRun, "HEAD_SHA="+head, "CANDIDATES="+candidates)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ci_prior_verdict.py: %v\n%s", err, stderr.String())
	}
	outputs := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("output line %q is not key=value", line)
		}
		outputs[k] = v
	}
	return outputs, stderr.String()
}

const priorVerdictCI = `name: CI
on:
  merge_group:
jobs:
  go:
    runs-on: ubuntu-latest
  # TLA+ models.
  formal-models:
    uses: ./.github/workflows/formal.yml
  operator-kind:
    uses: ./.github/workflows/operator-apply-kind.yml
`

var priorVerdictBase = map[string]string{
	".github/workflows/ci.yml":     priorVerdictCI,
	".github/workflows/formal.yml": "formal v1",
	"formal/delivery/Model.tla":    "model v1",
	"api/main.go":                  "api v1",
}

func withFiles(base map[string]string, changes map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range changes {
		if v == "" {
			delete(out, k)
			continue
		}
		out[k] = v
	}
	return out
}

func TestPriorVerdictReusesWhatAGreenFullTierRunAtTheSameInputsVerified(t *testing.T) {
	cases := []struct {
		name string
		// head's files differ from develop's by these (an empty value removes the file).
		change map[string]string
		// The run recorded for develop's head: event and CI gate conclusion. Empty: none.
		event, gate     string
		tree, formal    string
		referenceIsHead bool
	}{
		{name: "a push of the merge group's own commit", change: nil, event: "merge_group", gate: "success",
			tree: "reused", formal: "reused", referenceIsHead: true},
		{name: "a merge group that changes code outside the models", change: map[string]string{"api/main.go": "api v2"},
			event: "merge_group", gate: "success", tree: "run", formal: "reused"},
		{name: "a merge group that changes a model", change: map[string]string{"formal/delivery/Model.tla": "model v2"},
			event: "merge_group", gate: "success", tree: "run", formal: "run"},
		{name: "a merge group that adds a model", change: map[string]string{"formal/runs/New.tla": "new"},
			event: "merge_group", gate: "success", tree: "run", formal: "run"},
		{name: "a merge group that changes another job of ci.yml",
			change: map[string]string{".github/workflows/ci.yml": strings.Replace(priorVerdictCI, "operator-apply-kind.yml", "operator-apply-kind.yml\n    secrets: inherit", 1)},
			event: "merge_group", gate: "success", tree: "run", formal: "reused"},
		{name: "a merge group that changes only comments of ci.yml",
			change: map[string]string{".github/workflows/ci.yml": strings.Replace(priorVerdictCI, "# TLA+ models.", "# TLA+ models, checked by TLC.", 1)},
			event: "merge_group", gate: "success", tree: "run", formal: "reused"},
		{name: "a merge group that changes the formal-models job",
			change: map[string]string{".github/workflows/ci.yml": strings.Replace(priorVerdictCI, "uses: ./.github/workflows/formal.yml", "uses: ./.github/workflows/formal.yml\n    with: {profile: deep}", 1)},
			event: "merge_group", gate: "success", tree: "run", formal: "run"},
		{name: "a merge group that changes what every job of ci.yml inherits",
			change: map[string]string{".github/workflows/ci.yml": strings.Replace(priorVerdictCI, "on:\n", "permissions: {contents: read}\non:\n", 1)},
			event: "merge_group", gate: "success", tree: "run", formal: "run"},
		{name: "a merge group that removes the formal-models job",
			change: map[string]string{".github/workflows/ci.yml": strings.Replace(priorVerdictCI, "  formal-models:\n    uses: ./.github/workflows/formal.yml\n", "", 1)},
			event: "merge_group", gate: "success", tree: "run", formal: "run"},
		{name: "a merge group that changes ci.yml whole", change: map[string]string{".github/workflows/ci.yml": "ci v2"},
			event: "merge_group", gate: "success", tree: "run", formal: "run"},
		{name: "a merge group that changes formal.yml", change: map[string]string{".github/workflows/formal.yml": "formal v2"},
			event: "merge_group", gate: "success", tree: "run", formal: "run"},
		{name: "a merge group that removes formal.yml", change: map[string]string{".github/workflows/formal.yml": ""},
			event: "merge_group", gate: "success", tree: "run", formal: "run"},
		{name: "the reference's gate failed", change: map[string]string{"api/main.go": "api v2"},
			event: "merge_group", gate: "failure", tree: "run", formal: "run"},
		{name: "the reference passed only the pull request tier", change: map[string]string{"api/main.go": "api v2"},
			event: "pull_request", gate: "success", tree: "run", formal: "run"},
		{name: "the reference passed a develop push", change: map[string]string{"api/main.go": "api v2"},
			event: "push", gate: "success", tree: "run", formal: "reused"},
		{name: "the reference has no run", change: map[string]string{"api/main.go": "api v2"},
			tree: "run", formal: "run"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := newVerdictAPI()
			develop := g.commit(priorVerdictBase)
			head := develop
			if c.change != nil {
				head = g.commit(withFiles(priorVerdictBase, c.change))
			}
			if c.event != "" {
				g.run("100", develop, c.event, c.gate)
			}
			g.branches["develop"] = develop
			candidates := "refs/heads/develop"
			if c.referenceIsHead {
				candidates = head
			}
			out, stderr := priorVerdict(t, g, head, candidates, "999")
			if out["tree"] != c.tree || out["formal"] != c.formal {
				t.Errorf("tree=%s formal=%s, want tree=%s formal=%s\n%s", out["tree"], out["formal"], c.tree, c.formal, stderr)
			}
			reused := c.tree == "reused" || c.formal == "reused"
			if reused && (out["reference"] != develop || out["reference_run"] != "https://github.test/runs/100") {
				t.Errorf("a reuse names reference %q run %q, want %s and its run", out["reference"], out["reference_run"], develop)
			}
		})
	}
}

func TestPriorVerdictNeverCountsTheRunAskingForIt(t *testing.T) {
	g := newVerdictAPI()
	head := g.commit(priorVerdictBase)
	g.run("555", head, "push", "success")
	out, _ := priorVerdict(t, g, head, head, "555")
	if out["tree"] != "run" || out["formal"] != "run" || out["reference"] != "" {
		t.Errorf("the run's own gate was taken as a prior verdict: %v", out)
	}
}

func TestPriorVerdictTriesTheCandidatesInOrder(t *testing.T) {
	g := newVerdictAPI()
	develop := g.commit(priorVerdictBase)
	parent := g.commit(withFiles(priorVerdictBase, map[string]string{"api/main.go": "api v2"}))
	head := g.commit(withFiles(priorVerdictBase, map[string]string{"api/main.go": "api v3"}))
	g.run("1", develop, "merge_group", "success")
	g.branches["develop"] = develop
	// The parent, a queue entry still in progress, has no verdict yet: develop's head answers.
	out, stderr := priorVerdict(t, g, head, parent+" refs/heads/develop", "9")
	if out["reference"] != develop || out["formal"] != "reused" || out["tree"] != "run" {
		t.Errorf("want develop's head as the reference with the models reused, got %v\n%s", out, stderr)
	}
	// Once the parent is verified, it is the reference.
	g.run("2", parent, "merge_group", "success")
	out, stderr = priorVerdict(t, g, head, parent+" refs/heads/develop", "9")
	if out["reference"] != parent {
		t.Errorf("want the verified parent as the reference, got %v\n%s", out, stderr)
	}
}

func TestPriorVerdictRunsEverythingWhenTheAPICannotBeRead(t *testing.T) {
	g := newVerdictAPI()
	head := g.commit(priorVerdictBase)
	g.run("1", head, "merge_group", "success")
	g.broken = true
	out, stderr := priorVerdict(t, g, head, head, "9")
	if out["tree"] != "run" || out["formal"] != "run" || out["reference"] != "" {
		t.Errorf("an unreadable API reused something: %v", out)
	}
	if !strings.Contains(stderr, "::warning::") {
		t.Errorf("the fallback left no warning on the run:\n%s", stderr)
	}
}

// The jobs whose result a reused tree carries: they save no cache, so a push of a verified
// commit has nothing for them to do. go, race, public-checks and envtest-cache save the caches
// pull requests restore from develop, so they keep running.
var treeReusedJobs = []string{"tenant-isolation", "operator-admission", "k6-scripts", "clone-runner-image",
	"source-images", "formal-models", "operator-kind", "matrix-issues"}

func TestCIJobsSkipOnlyWhenPriorVerdictReusedTheirInputs(t *testing.T) {
	jobs := ciJobs(t, "ci.yml")
	pv, ok := jobs["prior-verdict"]
	if !ok {
		t.Fatal("ci.yml has no prior-verdict job")
	}
	// And on a dispatch with reuse_audit, the nightly run without reuse, where it only reports.
	if pv.If != "github.event_name == 'push' || github.event_name == 'merge_group' || (github.event_name == 'workflow_dispatch' && inputs.reuse_audit)" {
		t.Errorf("prior-verdict must run on a push, a merge group and a reuse audit only, if %q", pv.If)
	}
	ran := false
	for _, step := range pv.Steps {
		ran = ran || strings.Contains(step.Run, ".github/scripts/ci_prior_verdict.py")
	}
	if !ran {
		t.Error("prior-verdict does not run .github/scripts/ci_prior_verdict.py")
	}
	for _, name := range treeReusedJobs {
		job := jobs[name]
		if !strings.Contains(strings.Join(toStrings(job.Needs), " "), "prior-verdict") {
			t.Errorf("%s does not need prior-verdict: %v", name, job.Needs)
		}
		guard := "needs.prior-verdict.outputs.tree != 'reused'"
		if name == "formal-models" {
			guard = "needs.prior-verdict.outputs.formal != 'reused'"
		}
		if !strings.Contains(job.If, guard) {
			t.Errorf("%s does not skip on a reused result: if %q", name, job.If)
		}
		// A prior-verdict that failed or was skipped must not skip the job with it.
		if !strings.Contains(job.If, "always()") && !strings.Contains(job.If, "!cancelled()") {
			t.Errorf("%s would be skipped with a failed or skipped prior-verdict: if %q", name, job.If)
		}
	}
	for _, name := range []string{"go", "race", "public-checks", "envtest-cache"} {
		if strings.Contains(jobs[name].If, "prior-verdict") || strings.Contains(strings.Join(toStrings(jobs[name].Needs), " "), "prior-verdict") {
			t.Errorf("%s saves a cache of develop and must not depend on prior-verdict", name)
		}
	}
	if !strings.Contains(strings.Join(toStrings(jobs["ci-gate"].Needs), " "), "prior-verdict") {
		t.Errorf("CI gate does not need prior-verdict: %v", jobs["ci-gate"].Needs)
	}
}

func TestCIGateAcceptsASkipOnlyForAResultPriorVerdictReused(t *testing.T) {
	push := map[string]string{"IS_PR": "false", "FULL_TIER": "true", "RACE": "success", "CHANGES": "skipped",
		"PINS_CHANGED": "", "PREPROD_PINS": "skipped", "FORMAL": "success", "FORMAL_CHANGED": ""}
	reusedTree := map[string]string{"TREE_REUSED": "reused", "FORMAL_REUSED": "reused",
		"PRIOR_REFERENCE": "abc", "PRIOR_REFERENCE_RUN": "https://github.test/runs/1",
		"TENANT": "skipped", "OPERATOR_ADMISSION": "skipped", "K6_SCRIPTS": "skipped", "CLONE_RUNNER": "skipped",
		"SOURCE_IMAGES": "skipped", "FORMAL": "skipped", "OPERATOR_KIND": "skipped", "MATRIX_ISSUES": "skipped"}
	for _, name := range []string{"OPERATOR_ADMISSION_ADMISSION", "OPERATOR_ADMISSION_BARRIER_0", "OPERATOR_ADMISSION_BARRIER_1",
		"OPERATOR_ADMISSION_BARRIER_2", "OPERATOR_ADMISSION_BARRIER_3", "OPERATOR_ADMISSION_WORKLOADS",
		"OPERATOR_ADMISSION_WORKLOADS_APPLY", "OPERATOR_ADMISSION_RELEASEAPPLY_0", "OPERATOR_ADMISSION_RELEASEAPPLY_1",
		"OPERATOR_ADMISSION_RELEASEAPPLY_2", "OPERATOR_ADMISSION_RELEASEAPPLY_3", "OPERATOR_ADMISSION_CONTROLLERS_UNITS",
		"OPERATOR_ADMISSION_CONTROLLERS_TENANT", "OPERATOR_ADMISSION_CONTROLLERS_ROUTES"} {
		reusedTree[name] = ""
	}
	pr := map[string]string{"PINS_CHANGED": "false", "PREPROD_PINS": "skipped"}
	reusedFormal := map[string]string{"EVENT": "merge_group", "FORMAL_REUSED": "reused", "FORMAL": "skipped",
		"PRIOR_REFERENCE": "abc", "PRIOR_REFERENCE_RUN": "https://github.test/runs/1"}
	cases := []struct {
		name    string
		layers  []map[string]string
		wantErr bool
	}{
		{"push, nothing reused, all green", []map[string]string{push}, false},
		{"push of a verified tree, its jobs skipped", []map[string]string{push, reusedTree}, false},
		{"push of a verified tree, a job ran anyway", []map[string]string{push, reusedTree, {"TENANT": "success"}}, true},
		{"push of a verified tree, a job failed", []map[string]string{push, reusedTree, {"OPERATOR_KIND": "failure"}}, true},
		{"push of a verified tree, a cache owner skipped", []map[string]string{push, reusedTree, {"GO": "skipped"}}, true},
		{"push of a verified tree, no reference named", []map[string]string{push, reusedTree, {"PRIOR_REFERENCE_RUN": ""}}, true},
		{"tree reused without the models", []map[string]string{push, reusedTree, {"FORMAL_REUSED": "run", "FORMAL": "success"}}, true},
		{"merge group with the models reused", []map[string]string{push, reusedFormal}, false},
		{"merge group with the models reused, kind skipped", []map[string]string{push, reusedFormal, {"OPERATOR_KIND": "skipped"}}, true},
		{"merge group, models not reused, skipped", []map[string]string{push, {"EVENT": "merge_group", "FORMAL": "skipped"}}, true},
		{"prior-verdict failed", []map[string]string{push, {"PRIOR_VERDICT": "failure", "TREE_REUSED": "", "FORMAL_REUSED": ""}}, true},
		{"prior-verdict answered nonsense", []map[string]string{push, {"FORMAL_REUSED": "maybe"}}, true},
		{"pull request with a prior verdict", []map[string]string{pr, {"PRIOR_VERDICT": "success"}}, true},
		{"pull request claiming a reuse", []map[string]string{pr, {"TREE_REUSED": "reused"}}, true},
		{"pull request, prior-verdict skipped", []map[string]string{pr}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := map[string]string{}
			for _, layer := range c.layers {
				for k, v := range layer {
					env[k] = v
				}
			}
			out, err := runCIGate(t, env)
			if (err != nil) != c.wantErr {
				t.Errorf("err = %v, want failure %v:\n%s", err, c.wantErr, out)
			}
		})
	}
}
