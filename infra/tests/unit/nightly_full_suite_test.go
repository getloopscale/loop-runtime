// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// Every night ci-reuse-audit.yml runs ci.yml on develop with nothing reused and nothing scoped:
// every mutant of the operators and of the workflow run guards, and every group of the quick
// TLA+ models. A failure there opens an issue, or comments on the open one
// (.github/scripts/nightly_failures.sh); it blocks nothing, as no pull request waits on it.

const nightlyIssueTitle = "The nightly run of the mutants and the TLA+ models failed on develop"

type nightlyAPI struct {
	mu       sync.Mutex
	open     []map[string]any
	requests []string
	bodies   []string
}

func (a *nightlyAPI) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		a.requests = append(a.requests, r.Method+" "+r.URL.Path)
		a.bodies = append(a.bodies, string(body))
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/issues":
			open := a.open
			if open == nil {
				open = []map[string]any{}
			}
			_ = json.NewEncoder(w).Encode(open)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/issues":
			_, _ = w.Write([]byte(`{"number": 7}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
			_, _ = w.Write([]byte(`{"id": 1}`))
		default:
			http.Error(w, "unexpected", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func runNightlyFailures(t *testing.T, api *nightlyAPI, results string) (string, int) {
	t.Helper()
	srv := api.server(t)
	cmd := exec.Command("bash", filepath.Join(repoRoot(), ".github", "scripts", "nightly_failures.sh"))
	cmd.Env = append(os.Environ(), "TOKEN=t", "GITHUB_API_URL="+srv.URL, "GITHUB_REPOSITORY=o/r",
		"RUN_URL=https://example.test/run/1", "GITHUB_SHA="+strings.Repeat("a", 40), "RESULTS="+results)
	return exitOf(t, cmd)
}

func TestTheNightlyRunOpensAnIssueWhenAMutantOrAModelFails(t *testing.T) {
	api := &nightlyAPI{}
	out, code := runNightlyFailures(t, api, "operator-admission|failure\ntenant-isolation|success\nformal-models|success\n")
	if code != 0 || !slices.Contains(api.requests, "POST /repos/o/r/issues") {
		t.Fatalf("a failed operator-admission exited %d and asked %v, want an issue opened:\n%s", code, api.requests, out)
	}
	last := api.bodies[len(api.bodies)-1]
	if !strings.Contains(last, nightlyIssueTitle) || !strings.Contains(last, "operator-admission") || !strings.Contains(last, "https://example.test/run/1") {
		t.Errorf("the issue does not name the title, the failed job and the run: %s", last)
	}
}

func TestTheNightlyRunCommentsOnTheOpenIssue(t *testing.T) {
	api := &nightlyAPI{open: []map[string]any{{"number": 41, "title": nightlyIssueTitle}}}
	out, code := runNightlyFailures(t, api, "operator-admission|success\ntenant-isolation|success\nformal-models|failure\n")
	if code != 0 || !slices.Contains(api.requests, "POST /repos/o/r/issues/41/comments") || slices.Contains(api.requests, "POST /repos/o/r/issues") {
		t.Fatalf("a failure with #41 open exited %d and asked %v, want a comment on #41 alone:\n%s", code, api.requests, out)
	}
}

func TestTheNightlyRunOpensNothingWhenEverythingPassed(t *testing.T) {
	api := &nightlyAPI{}
	out, code := runNightlyFailures(t, api, "operator-admission|success\ntenant-isolation|success\nformal-models|success\n")
	if code != 0 || len(api.requests) != 0 {
		t.Fatalf("a green night exited %d and asked %v, want nothing asked:\n%s", code, api.requests, out)
	}
}

// The report is a step of ci.yml's reuse-audit job, which runs after the mutant and model jobs
// whatever they did and which CI gate does not wait on; the step runs on the nightly dispatch
// alone, which ci-reuse-audit.yml starts on a schedule.
func TestTheNightlyReportRunsOnTheNightlyDispatchAndBlocksNothing(t *testing.T) {
	jobs := ciJobs(t, "ci.yml")
	job, ok := jobs["reuse-audit"]
	if !ok {
		t.Fatal("ci.yml has no reuse-audit job")
	}
	if !strings.Contains(job.If, "always()") {
		t.Errorf("reuse-audit runs if %q, want it to run whatever the jobs it reads did", job.If)
	}
	var report ciStep
	for _, s := range job.Steps {
		if strings.Contains(s.Run, "nightly_failures.sh") {
			report = s
		}
	}
	if report.Run == "" {
		t.Fatal("no step of reuse-audit runs .github/scripts/nightly_failures.sh")
	}
	for _, want := range []string{"workflow_dispatch", "inputs.reuse_audit"} {
		if !strings.Contains(report.If, want) {
			t.Errorf("the nightly report runs if %q, want it to hold %q", report.If, want)
		}
	}
	needs, _ := job.Needs.([]any)
	for _, want := range []string{"operator-admission", "tenant-isolation", "formal-models"} {
		if !slices.Contains(needs, any(want)) {
			t.Errorf("reuse-audit needs %v, want %s among them", needs, want)
		}
	}
	if gateNeeds, _ := jobs["ci-gate"].Needs.([]any); slices.Contains(gateNeeds, any("reuse-audit")) {
		t.Error("CI gate waits on reuse-audit: the nightly report must block nothing")
	}
	if !strings.Contains(readRepoFile(t, ".github", "workflows", "ci-reuse-audit.yml"), "schedule:") {
		t.Error("ci-reuse-audit.yml has no schedule")
	}
}
