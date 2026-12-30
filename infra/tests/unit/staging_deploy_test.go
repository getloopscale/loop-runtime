// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// infra/staging/deploy.sh is run against a GitHub and a registry served by the test, a
// local git repository standing in for getloopscale/loop-runtime, and a platform command
// that records the values it was given instead of running helmfile.

const deployRepo = "getloopscale/loop-runtime"

type fakeGitHub struct {
	mu        sync.Mutex
	runs      []map[string]any
	published map[string]bool // "<image>:<tag>"
	statuses  []map[string]string
	committed time.Time
	// registryLogin, when set, is the "user:password" the registry's token endpoint demands
	// at /v2/token with service=container_registry, as a registry that issues no anonymous
	// tokens does. The anonymous /token of GHCR then answers 401.
	registryLogin string
	// app, when set, issues the staging App's installation tokens at /app/, and auths
	// records the Authorization header of every other call to the GitHub API.
	app   *fakeGitHubApp
	auths []string
	// statusAnswer, when set, is the body the combined status endpoint answers instead.
	statusAnswer string
	// The registry's side of the pin search, counted apart from mu so that manifest reads can
	// overlap: tokens is how many pull tokens were issued, inflight and maxInflight the manifest
	// reads open now and at most, and headDelay how long the read of a tag takes.
	registry    sync.Mutex
	tokens      int
	inflight    int
	maxInflight int
	headDelay   map[string]time.Duration // "<image>:<tag>"
}

// manifest answers a HEAD of a manifest without holding mu, as a registry serves reads at once.
func (f *fakeGitHub) manifest(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v2/getloopscale/")
	image, tag, _ := strings.Cut(rest, "/manifests/")
	f.registry.Lock()
	f.inflight++
	f.maxInflight = max(f.maxInflight, f.inflight)
	delay := f.headDelay[image+":"+tag]
	f.registry.Unlock()
	time.Sleep(delay)
	f.mu.Lock()
	published := f.published[image+":"+tag]
	f.mu.Unlock()
	f.registry.Lock()
	f.inflight--
	f.registry.Unlock()
	if published {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.app != nil && strings.HasPrefix(r.URL.Path, "/app/") {
		f.app.ServeHTTP(w, r)
		return
	}
	if r.Method == http.MethodHead && strings.HasPrefix(r.URL.Path, "/v2/getloopscale/") {
		f.manifest(w, r)
		return
	}
	if r.URL.Path == "/token" || r.URL.Path == "/v2/token" {
		f.registry.Lock()
		f.tokens++
		f.registry.Unlock()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.HasPrefix(r.URL.Path, "/repos/") {
		f.auths = append(f.auths, r.Header.Get("Authorization"))
	}
	switch {
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/repos/"+deployRepo+"/statuses/"):
		body, _ := io.ReadAll(r.Body)
		// Gitea reads a body that does not say it is JSON as a form, and records a status with
		// every field empty; GitHub accepts it. Answer as the stricter of the two.
		status := map[string]string{}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			_ = json.Unmarshal(body, &status)
		}
		status["sha"] = strings.TrimPrefix(r.URL.Path, "/repos/"+deployRepo+"/statuses/")
		f.statuses = append(f.statuses, status)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("{}"))
	case r.URL.Path == "/repos/"+deployRepo+"/actions/runs":
		_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": f.runs})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/"+deployRepo+"/commits/") && strings.HasSuffix(r.URL.Path, "/statuses"):
		// The statuses of one commit, newest first, as GitHub lists them.
		// A page holds per_page of them (30 by default), as GitHub pages it.
		sha := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/"+deployRepo+"/commits/"), "/statuses")
		perPage := 30
		if n, err := strconv.Atoi(r.URL.Query().Get("per_page")); err == nil {
			perPage = min(n, 100)
		}
		list := []map[string]string{}
		for i := len(f.statuses) - 1; i >= 0 && len(list) < perPage; i-- {
			if f.statuses[i]["sha"] == sha {
				list = append(list, f.statuses[i])
			}
		}
		_ = json.NewEncoder(w).Encode(list)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/"+deployRepo+"/commits/") && strings.HasSuffix(r.URL.Path, "/status"):
		// The combined status: the newest status of each context, as GitHub answers it.
		if f.statusAnswer != "" {
			_, _ = w.Write([]byte(f.statusAnswer))
			return
		}
		sha := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/"+deployRepo+"/commits/"), "/status")
		seen := map[string]bool{}
		latest := []map[string]string{}
		for i := len(f.statuses) - 1; i >= 0; i-- {
			if st := f.statuses[i]; st["sha"] == sha && !seen[st["context"]] {
				seen[st["context"]] = true
				latest = append(latest, st)
			}
		}
		// Paged as GitHub pages it: per_page contexts (30 by default, 100 at most) from page.
		perPage, page := 30, 1
		if n, err := strconv.Atoi(r.URL.Query().Get("per_page")); err == nil {
			perPage = min(n, 100)
		}
		if n, err := strconv.Atoi(r.URL.Query().Get("page")); err == nil && n > 0 {
			page = n
		}
		from, to := min((page-1)*perPage, len(latest)), min(page*perPage, len(latest))
		_ = json.NewEncoder(w).Encode(map[string]any{"sha": sha, "statuses": latest[from:to], "total_count": len(latest)})
	case strings.HasPrefix(r.URL.Path, "/repos/"+deployRepo+"/commits/"):
		_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]any{"committer": map[string]any{"date": f.committed.UTC().Format(time.RFC3339)}}})
	case r.URL.Path == "/token" && f.registryLogin == "":
		_, _ = w.Write([]byte(`{"token":"anonymous"}`))
	case r.URL.Path == "/v2/token" && f.registryLogin != "":
		user, password, ok := r.BasicAuth()
		if !ok || user+":"+password != f.registryLogin || r.URL.Query().Get("service") != "container_registry" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"token":"authenticated"}`))
	case r.URL.Path == "/token":
		w.WriteHeader(http.StatusUnauthorized)
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.String(), http.StatusTeapot)
	}
}

// post records a status on a commit, as the validation posts its own.
func (f *fakeGitHub) post(sha, context, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses = append(f.statuses, map[string]string{"sha": sha, "context": context, "state": state})
}

func (f *fakeGitHub) contexts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, s := range f.statuses {
		out = append(out, s["context"]+"="+s["state"])
	}
	return out
}

type deployHarness struct {
	t        *testing.T
	github   *fakeGitHub
	server   *httptest.Server
	remote   string
	state    string
	calls    string // file the fake platform appends the state values of every call to
	exitCode string
	// validated is the file the fake validation appends the commit of every call to, and
	// validateExit the code it exits with.
	validated    string
	validateExit string
	// extraEnv is appended to the environment of deploy.sh.
	extraEnv []string
	// script is the deploy.sh the timer runs; empty, the repository's.
	script string
	// platformOutput is a line the fake platform prints before it exits.
	platformOutput string
	// clusters is what the fake emulator lists as its EKS clusters, one a line; nil, every
	// staging cluster. clustersExit is the code the listing exits with.
	clusters     *string
	clustersExit string
}

const stagingPins = `platformImages:
  registry: "ghcr.io/getloopscale/"
  tags:
    loopruntime-api: "develop-1111111"
    loopruntime-minio: "develop-1111111"
    loopconsole: "develop-ccccccc"
`

func run(t *testing.T, dir string, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newDeployHarness(t *testing.T) *deployHarness {
	t.Helper()
	for _, tool := range []string{"git", "curl", "jq", "yq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("infra/staging/deploy.sh needs %s on PATH (yq is mikefarah/yq v4): %v", tool, err)
		}
	}
	root := t.TempDir()
	remote := filepath.Join(root, "loop-runtime")
	if err := os.MkdirAll(filepath.Join(remote, "infra/helmfile/environments"), 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, remote, "git", "init", "--quiet", "--initial-branch=develop")
	h := &deployHarness{t: t, remote: remote, state: filepath.Join(root, "state"), calls: filepath.Join(root, "calls"), exitCode: "0",
		validated: filepath.Join(root, "validated"), validateExit: "0"}
	h.commit(stagingPins)
	h.github = &fakeGitHub{published: map[string]bool{}, committed: time.Now(), headDelay: map[string]time.Duration{}}
	h.server = httptest.NewServer(h.github)
	t.Cleanup(h.server.Close)
	return h
}

// commit adds a commit with the given staging environment and returns its SHA.
func (h *deployHarness) commit(environment string) string {
	h.t.Helper()
	path := filepath.Join(h.remote, "infra/helmfile/environments/staging.yaml")
	if err := os.WriteFile(path, []byte(environment), 0o644); err != nil {
		h.t.Fatal(err)
	}
	run(h.t, h.remote, "git", "add", "-A")
	run(h.t, h.remote, "git", "commit", "--quiet", "--allow-empty", "-m", "change")
	return run(h.t, h.remote, "git", "rev-parse", "HEAD")
}

func (h *deployHarness) artifactsRun(status, conclusion string) {
	h.artifactsRunAttempt(status, conclusion, 1)
}

// artifactsRunAttempt is the commit's artifacts run at its attempt-th attempt: a re-run
// keeps the run's id and raises run_attempt, as GitHub reports it.
func (h *deployHarness) artifactsRunAttempt(status, conclusion string, attempt int) {
	h.github.mu.Lock()
	defer h.github.mu.Unlock()
	h.github.runs = []map[string]any{{"id": 7, "run_attempt": attempt, "name": "artifacts", "status": status, "conclusion": conclusion, "created_at": time.Now().UTC().Format(time.RFC3339)}}
}

func (h *deployHarness) deploy() (string, error) {
	h.t.Helper()
	token := filepath.Join(h.t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("status-token"), 0o600); err != nil {
		h.t.Fatal(err)
	}
	platform := filepath.Join(h.t.TempDir(), "platform")
	platformScript := fmt.Sprintf("#!/usr/bin/env bash\ncat \"$STAGING_STATE_VALUES\" >> %q\necho >> %q\necho \"${STAGING_RELEASE_STATE:-}\" > %q\necho %q\nexit %s\n", h.calls, h.calls, h.calls+".release-state", h.platformOutput, h.exitCode)
	if err := os.WriteFile(platform, []byte(platformScript), 0o755); err != nil {
		h.t.Fatal(err)
	}
	validate := filepath.Join(h.t.TempDir(), "validate")
	validateScript := fmt.Sprintf("#!/usr/bin/env bash\necho \"$1\" >> %q\nexit %s\n", h.validated, h.validateExit)
	if err := os.WriteFile(validate, []byte(validateScript), 0o755); err != nil {
		h.t.Fatal(err)
	}
	clusters := "loop-runtime-staging-core\nloop-runtime-staging-build\nloop-runtime-staging-cell-0\nloop-runtime-staging-cell-1\nloop-runtime-staging-secrets\n"
	if h.clusters != nil {
		clusters = *h.clusters
	}
	clustersFile := filepath.Join(h.t.TempDir(), "clusters")
	if err := os.WriteFile(clustersFile, []byte(clusters), 0o644); err != nil {
		h.t.Fatal(err)
	}
	clustersExit := h.clustersExit
	if clustersExit == "" {
		clustersExit = "0"
	}
	script := h.script
	if script == "" {
		script = filepath.Join(repoRoot(), "infra/staging/deploy.sh")
	}
	cmd := exec.Command("bash", script)
	cmd.Env = append(os.Environ(),
		"DEPLOY_VALIDATE_CMD="+validate,
		"DEPLOY_REMOTE="+h.remote,
		"DEPLOY_GITHUB_API="+h.server.URL,
		"DEPLOY_REGISTRY="+h.server.URL,
		"DEPLOY_STATE_DIR="+h.state,
		"DEPLOY_STATUS_TOKEN_FILE="+token,
		"DEPLOY_PLATFORM_CMD="+platform,
	)
	// The fake commits carry no push-rules.sh, and a deploy without it fails.
	cmd.Env = append(cmd.Env, "DEPLOY_METRICS_STORE_CMD=true")
	cmd.Env = append(cmd.Env, fmt.Sprintf("DEPLOY_CLUSTERS_CMD=cat %q; exit %s", clustersFile, clustersExit))
	cmd.Env = append(cmd.Env, h.extraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// deployedTags is the platformImages.tags of every platform call, oldest first.
func (h *deployHarness) deployedTags() []map[string]string {
	h.t.Helper()
	data, err := os.ReadFile(h.calls)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	var calls []map[string]string
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	for decoder.More() {
		var values struct {
			PlatformImages struct {
				Tags map[string]string `json:"tags"`
			} `json:"platformImages"`
		}
		if err := decoder.Decode(&values); err != nil {
			h.t.Fatalf("the platform got state values that are not JSON: %v\n%s", err, data)
		}
		calls = append(calls, values.PlatformImages.Tags)
	}
	return calls
}

func TestStagingDeployPinsTheImagesTheCommitPublishedAndKeepsTheOthers(t *testing.T) {
	h := newDeployHarness(t)
	sha := h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	h.github.published["loopruntime-api:develop-"+sha[:7]] = true

	out, err := h.deploy()

	if err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	calls := h.deployedTags()
	if len(calls) != 1 {
		t.Fatalf("the platform ran %d times, want 1\n%s", len(calls), out)
	}
	want := map[string]string{"loopruntime-api": "develop-" + sha[:7], "loopruntime-minio": "develop-1111111", "loopconsole": "develop-ccccccc"}
	for image, tag := range want {
		if calls[0][image] != tag {
			t.Errorf("%s deployed as %q, want %q", image, calls[0][image], tag)
		}
	}
	if got := strings.Join(h.github.contexts(), ","); got != "staging/deploy=pending,staging/deploy=success" {
		t.Errorf("statuses %s, want pending then success", got)
	}
}

// validatedCommits is the commit of every validation the deploys ran, oldest first.
func (h *deployHarness) validatedCommits() []string {
	h.t.Helper()
	data, err := os.ReadFile(h.validated)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return strings.Fields(string(data))
}

// The platform task syncs only the releases whose inputs changed when it is given a directory
// to keep its records in (infra/staging/sync-changed.sh). The deploy gives it one under its
// state; the rebuild gives none, and stays a full sync.
func TestStagingDeployGivesThePlatformTaskItsReleaseRecords(t *testing.T) {
	h := newDeployHarness(t)
	h.commit(stagingPins)
	h.artifactsRun("completed", "success")
	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	got, err := os.ReadFile(h.calls + ".release-state")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(h.state, "releases"); strings.TrimSpace(string(got)) != want {
		t.Fatalf("STAGING_RELEASE_STATE = %q, want %q", strings.TrimSpace(string(got)), want)
	}
}

func TestStagingDeployValidatesTheCommitItDeployed(t *testing.T) {
	h := newDeployHarness(t)
	sha := h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")

	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}

	if got := h.validatedCommits(); len(got) != 1 || got[0] != sha {
		t.Errorf("validated %v, want the deployed commit %s once", got, sha)
	}
}

func TestStagingDeployDoesNotValidateACommitThatFailedToDeploy(t *testing.T) {
	h := newDeployHarness(t)
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	h.exitCode = "3"

	_, _ = h.deploy()

	if got := h.validatedCommits(); len(got) != 0 {
		t.Errorf("validated %v after a failed platform run", got)
	}
}

func TestStagingDeployFailsWhenTheValidationFails(t *testing.T) {
	h := newDeployHarness(t)
	sha := h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	h.validateExit = "1"

	out, err := h.deploy()

	if err == nil {
		t.Fatalf("a failed validation exited 0\n%s", out)
	}
	if got := strings.Join(h.github.contexts(), ","); got != "staging/deploy=pending,staging/deploy=success" {
		t.Errorf("statuses %s: the deploy itself succeeded, the validation reports its own", got)
	}
	// The commit stays handled: a validation that reported its failure is not retried.
	h.github.post(sha, "staging/validate", "failure")
	if out, err := h.deploy(); err != nil {
		t.Fatalf("second run failed: %v\n%s", err, out)
	}
	if got := h.validatedCommits(); len(got) != 1 {
		t.Errorf("validated %d times, want once", len(got))
	}
}

func TestStagingDeployKeepsTheConsolePinsFromGit(t *testing.T) {
	h := newDeployHarness(t)
	sha := h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	h.github.published["loopconsole:develop-"+sha[:7]] = true

	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}

	if got := h.deployedTags()[0]["loopconsole"]; got != "develop-ccccccc" {
		t.Errorf("loopconsole deployed as %q: the console's images keep the pin in git", got)
	}
}

// looptrace is built by getloopscale/looptrace, so no commit of this repository publishes
// it: the only way its image moves is the pin in git. A deploy that kept the previous
// deploy's tag for it would never roll a new one out.
func TestStagingDeployFollowsTheGitPinOfAnImageAnotherRepositoryBuilds(t *testing.T) {
	h := newDeployHarness(t)
	h.commit(stagingPins + "    looptrace: \"develop-aaaaaaa\"\n")
	h.artifactsRun("completed", "success")
	if out, err := h.deploy(); err != nil {
		t.Fatalf("first deploy failed: %v\n%s", err, out)
	}
	h.commit(stagingPins + "    looptrace: \"develop-bbbbbbb\"\n")

	if out, err := h.deploy(); err != nil {
		t.Fatalf("second deploy failed: %v\n%s", err, out)
	}

	calls := h.deployedTags()
	if len(calls) != 2 {
		t.Fatalf("the platform ran %d times, want 2", len(calls))
	}
	if got := calls[1]["looptrace"]; got != "develop-bbbbbbb" {
		t.Errorf("looptrace deployed as %q after its pin moved to develop-bbbbbbb", got)
	}
}

func TestStagingDeployKeepsThePreviousDeploysTagForAnImageTheCommitDidNotBuild(t *testing.T) {
	h := newDeployHarness(t)
	first := h.commit(stagingPins + "# first\n")
	h.artifactsRun("completed", "success")
	h.github.published["loopruntime-api:develop-"+first[:7]] = true
	if out, err := h.deploy(); err != nil {
		t.Fatalf("first deploy failed: %v\n%s", err, out)
	}
	second := h.commit(stagingPins + "# second\n")
	h.github.published["loopruntime-minio:develop-"+second[:7]] = true

	if out, err := h.deploy(); err != nil {
		t.Fatalf("second deploy failed: %v\n%s", err, out)
	}

	calls := h.deployedTags()
	if len(calls) != 2 {
		t.Fatalf("the platform ran %d times, want 2", len(calls))
	}
	if calls[1]["loopruntime-api"] != "develop-"+first[:7] || calls[1]["loopruntime-minio"] != "develop-"+second[:7] {
		t.Errorf("second deploy pinned %v", calls[1])
	}
}

func TestStagingDeployDoesNotDeployACommitWhoseImagesFailedToBuild(t *testing.T) {
	h := newDeployHarness(t)
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "failure")

	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}

	if calls := h.deployedTags(); len(calls) != 0 {
		t.Errorf("the platform ran for a commit whose artifacts failed: %v", calls)
	}
	if got := strings.Join(h.github.contexts(), ","); got != "staging/deploy=failure" {
		t.Errorf("statuses %s, want one failure", got)
	}
}

// A failed artifacts run is often a transient registry error, fixed by re-running the
// failed job. The re-run must reach staging; the failure itself is reported once.
func TestStagingDeployDeploysACommitWhoseFailedImageBuildWasRerun(t *testing.T) {
	h := newDeployHarness(t)
	h.commit(stagingPins + "# change\n")
	h.artifactsRunAttempt("completed", "failure", 1)
	for range 2 {
		if out, err := h.deploy(); err != nil {
			t.Fatalf("deploy failed: %v\n%s", err, out)
		}
	}
	if got := strings.Join(h.github.contexts(), ","); got != "staging/deploy=failure" {
		t.Fatalf("statuses %s after two runs over one failed build, want one failure", got)
	}

	h.artifactsRunAttempt("completed", "success", 2)
	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy after the re-run failed: %v\n%s", err, out)
	}
	if calls := h.deployedTags(); len(calls) != 1 {
		t.Errorf("the platform ran %d times after the build was re-run, want 1", len(calls))
	}
}

func TestStagingDeployWaitsWhileTheImagesAreBuilding(t *testing.T) {
	h := newDeployHarness(t)
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("in_progress", "")

	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}

	if calls := h.deployedTags(); len(calls) != 0 {
		t.Errorf("the platform ran while the artifacts run was in progress")
	}
	if statuses := h.github.contexts(); len(statuses) != 0 {
		t.Errorf("a waiting deploy posted %v", statuses)
	}
}

func TestStagingDeployHandlesACommitOnce(t *testing.T) {
	h := newDeployHarness(t)
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")

	for range 2 {
		if out, err := h.deploy(); err != nil {
			t.Fatalf("deploy failed: %v\n%s", err, out)
		}
	}

	if calls := h.deployedTags(); len(calls) != 1 {
		t.Errorf("the platform ran %d times for one commit, want 1", len(calls))
	}
}

func TestStagingDeployReportsAFailedPlatformRun(t *testing.T) {
	h := newDeployHarness(t)
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	h.exitCode = "3"

	out, err := h.deploy()

	if err == nil {
		t.Fatalf("a failed platform run exited 0\n%s", out)
	}
	if !strings.Contains(out, "exited 3") {
		t.Errorf("the error does not name the exit code: %s", out)
	}
	if got := strings.Join(h.github.contexts(), ","); got != "staging/deploy=pending,staging/deploy=failure" {
		t.Errorf("statuses %s, want pending then failure", got)
	}
}

func TestStagingDeployRefusesToRunWithoutTheStatusToken(t *testing.T) {
	h := newDeployHarness(t)
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/deploy.sh"))
	cmd.Env = append(os.Environ(), "DEPLOY_REMOTE="+h.remote, "DEPLOY_STATE_DIR="+h.state, "DEPLOY_STATUS_TOKEN_FILE="+filepath.Join(h.state, "missing"))

	out, err := cmd.CombinedOutput()

	if err == nil || !strings.Contains(string(out), "Commit statuses") {
		t.Fatalf("got %v: %s", err, out)
	}
}

func TestStagingPlatformLayersTheDeploysStateValuesOverEveryHelmfile(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, helmfile := range []string{"core", "build", "cell"} {
		line := "infra/helmfile/" + helmfile + ".helmfile.yaml.gotmpl -e staging ${STAGING_STATE_VALUES:+--state-values-file \"$STAGING_STATE_VALUES\"} sync"
		if !strings.Contains(text, line) {
			t.Errorf("the %s sync does not take STAGING_STATE_VALUES", helmfile)
		}
	}
}

// Every local chart with dependencies ran `helm dependency build`, which refreshed every
// chart repository first: 14 refreshes of about 6 s each on 77f3c2b. The platform task
// refreshes the repositories once, before the first sync, and every sync skips the refresh.
func TestStagingPlatformRefreshesTheChartRepositoriesOnce(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	syncs := regexp.MustCompile(`(?m)^.*\bhelmfile\b.* sync\b.*$`).FindAllString(text, -1)
	if len(syncs) == 0 {
		t.Fatal("taskfiles/staging.yml has no helmfile sync")
	}
	for _, sync := range syncs {
		if !strings.HasSuffix(sync, " sync --skip-refresh") {
			t.Errorf("this sync refreshes the chart repositories again: %s", strings.TrimSpace(sync))
		}
	}
	update := strings.Index(text, "helm repo update")
	if update < 0 || update > strings.Index(text, syncs[0]) {
		t.Error("the chart repositories are not refreshed once before the first sync")
	}
}

// A commit whose deploy failed still published its images. On 2026-12-01 the deploy of
// the commit that built loopruntime-api with shared artifacts failed on a chart download,
// the next head built no API image, and staging went on running an API from before it.
func TestStagingDeployPinsTheImageOfACommitWhoseDeployFailed(t *testing.T) {
	h := newDeployHarness(t)
	failed := h.commit(stagingPins + "# builds the api\n")
	h.artifactsRun("completed", "success")
	h.github.published["loopruntime-api:develop-"+failed[:7]] = true
	h.exitCode = "1"
	if out, err := h.deploy(); err == nil {
		t.Fatalf("the platform failed and the deploy passed\n%s", out)
	}
	h.exitCode = "0"
	h.commit(stagingPins + "# builds nothing\n")

	if out, err := h.deploy(); err != nil {
		t.Fatalf("second deploy failed: %v\n%s", err, out)
	}

	calls := h.deployedTags()
	if got := calls[len(calls)-1]["loopruntime-api"]; got != "develop-"+failed[:7] {
		t.Errorf("loopruntime-api deployed as %q, want develop-%s, the build of the commit whose deploy failed", got, failed[:7])
	}
}

// The timer deploys the head of develop, so a commit merged right before another is never
// deployed on its own; its images still have to reach staging.
func TestStagingDeployPinsTheImageOfACommitTheTimerSkipped(t *testing.T) {
	h := newDeployHarness(t)
	skipped := h.commit(stagingPins + "# builds the api\n")
	h.github.published["loopruntime-api:develop-"+skipped[:7]] = true
	h.commit(stagingPins + "# builds nothing\n")
	h.artifactsRun("completed", "success")

	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}

	if got := h.deployedTags()[0]["loopruntime-api"]; got != "develop-"+skipped[:7] {
		t.Errorf("loopruntime-api deployed as %q, want develop-%s", got, skipped[:7])
	}
}

// Of several builds since the running one, the newest is deployed.
func TestStagingDeployPinsTheNewestBuildSinceTheRunningOne(t *testing.T) {
	h := newDeployHarness(t)
	older := h.commit(stagingPins + "# older\n")
	newer := h.commit(stagingPins + "# newer\n")
	h.commit(stagingPins + "# head\n")
	h.github.published["loopruntime-api:develop-"+older[:7]] = true
	h.github.published["loopruntime-api:develop-"+newer[:7]] = true
	h.artifactsRun("completed", "success")

	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}

	if got := h.deployedTags()[0]["loopruntime-api"]; got != "develop-"+newer[:7] {
		t.Errorf("loopruntime-api deployed as %q, want the newest build develop-%s", got, newer[:7])
	}
}

// The timer runs a copy of deploy.sh that `task staging:deploy-timer` installed, and no
// deploy updates it. A commit that changed the script was deployed by the old copy, so
// loopstore and loopskills, which the commit added to the images whose pins follow git,
// kept the tags of an earlier deploy. The installed copy hands the run to the commit's own.
func TestStagingDeployRunsTheCommitsOwnCopyOfTheScript(t *testing.T) {
	h := newDeployHarness(t)
	installed, err := os.ReadFile(filepath.Join(repoRoot(), "infra/staging/deploy.sh"))
	if err != nil {
		t.Fatal(err)
	}
	h.script = filepath.Join(t.TempDir(), "deploy.sh")
	if err := os.WriteFile(h.script, installed, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	newer := strings.Replace(string(installed), "\n", fmt.Sprintf("\necho \"$0\" >> %q\n", marker), 1)
	if err := os.MkdirAll(filepath.Join(h.remote, "infra/staging"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.remote, "infra/staging/deploy.sh"), []byte(newer), 0o755); err != nil {
		t.Fatal(err)
	}
	h.commit(stagingPins + "# the script changed\n")
	h.artifactsRun("completed", "success")

	out, err := h.deploy()

	if err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	ran, _ := os.ReadFile(marker)
	if got := strings.Fields(string(ran)); len(got) != 1 || !strings.HasSuffix(got[0], "/checkout/infra/staging/deploy.sh") {
		t.Errorf("the commit's own deploy.sh ran %q, want once from the checkout\n%s", got, out)
	}
	if len(h.deployedTags()) != 1 {
		t.Errorf("the platform ran %d times, want 1", len(h.deployedTags()))
	}
	if got := strings.Join(h.github.contexts(), ","); got != "staging/deploy=pending,staging/deploy=success" {
		t.Errorf("statuses %s, want one pending then success", got)
	}
}

// edgeSetup gives the commit an edge Caddyfile and the host an installed one, and returns
// the installed path and the file the fake apply command appends its argument to. The
// deploy hands a changed Caddyfile to DEPLOY_EDGE_APPLY_CMD, which exits applyExit.
func (h *deployHarness) edgeSetup(committed, installed, applyExit string) (string, string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Join(h.remote, "infra/staging/edge"), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.remote, "infra/staging/edge/Caddyfile"), []byte(committed), 0o644); err != nil {
		h.t.Fatal(err)
	}
	dir := h.t.TempDir()
	installedPath := filepath.Join(dir, "Caddyfile")
	if err := os.WriteFile(installedPath, []byte(installed), 0o644); err != nil {
		h.t.Fatal(err)
	}
	applied := filepath.Join(dir, "applied")
	apply := filepath.Join(dir, "apply")
	applyScript := fmt.Sprintf("#!/usr/bin/env bash\necho \"$1\" >> %q\nexit %s\n", applied, applyExit)
	if err := os.WriteFile(apply, []byte(applyScript), 0o755); err != nil {
		h.t.Fatal(err)
	}
	h.extraEnv = append(h.extraEnv, "DEPLOY_EDGE_CADDYFILE="+installedPath, "DEPLOY_EDGE_APPLY_CMD="+apply)
	return installedPath, applied
}

func appliedFiles(t *testing.T, applied string) []string {
	t.Helper()
	data, err := os.ReadFile(applied)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(data))
}

// The edge Caddyfile was installed only by `task staging:edge`, so the browser header
// fix of #316 was merged, deployed and validated against the edge of an earlier commit,
// and the upload journey failed (#317). A deploy applies the commit's Caddyfile.
func TestStagingDeployAppliesTheCommitsEdgeCaddyfileWhenItChanged(t *testing.T) {
	h := newDeployHarness(t)
	_, applied := h.edgeSetup("new edge\n", "old edge\n", "0")
	sha := h.commit(stagingPins + "# the edge changed\n")
	h.artifactsRun("completed", "success")

	out, err := h.deploy()

	if err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	if got := appliedFiles(t, applied); len(got) != 1 || !strings.HasSuffix(got[0], "/checkout/infra/staging/edge/Caddyfile") {
		t.Errorf("applied %v, want the checkout's Caddyfile once\n%s", got, out)
	}
	if got := h.validatedCommits(); len(got) != 1 || got[0] != sha {
		t.Errorf("validated %v, want %s", got, sha)
	}
}

func TestStagingDeployLeavesTheEdgeAloneWhenItsCaddyfileDidNotChange(t *testing.T) {
	h := newDeployHarness(t)
	_, applied := h.edgeSetup("same edge\n", "same edge\n", "0")
	h.commit(stagingPins + "# nothing on the edge\n")
	h.artifactsRun("completed", "success")

	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}

	if got := appliedFiles(t, applied); len(got) != 0 {
		t.Errorf("applied %v, but the Caddyfile is the installed one", got)
	}
}

// An edge configuration that does not apply leaves the running edge as it was; the
// deploy reports the failure and does not validate a commit whose edge is not running.
func TestStagingDeployFailsWhenTheEdgeCaddyfileDoesNotApply(t *testing.T) {
	h := newDeployHarness(t)
	h.edgeSetup("broken edge\n", "old edge\n", "1")
	h.commit(stagingPins + "# a broken edge\n")
	h.artifactsRun("completed", "success")

	out, err := h.deploy()

	if err == nil {
		t.Fatalf("an edge that did not apply exited 0\n%s", out)
	}
	if !strings.Contains(out, "edge") {
		t.Errorf("the error does not name the edge: %s", out)
	}
	if got := strings.Join(h.github.contexts(), ","); got != "staging/deploy=pending,staging/deploy=failure" {
		t.Errorf("statuses %s, want pending then failure", got)
	}
	if got := h.validatedCommits(); len(got) != 0 {
		t.Errorf("validated %v with the edge not applied", got)
	}
}

// dbEntrySetup gives the commit a database entry (db-entry.sh and db-entry.nft) and the host
// installed copies, and returns the file the fake apply command records its runs in. The deploy
// runs DEPLOY_DB_ENTRY_APPLY_CMD when the commit's entry differs, which exits applyExit.
func (h *deployHarness) dbEntrySetup(committed, installed, applyExit string) string {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Join(h.remote, "infra/staging/edge"), 0o755); err != nil {
		h.t.Fatal(err)
	}
	dir := h.t.TempDir()
	for _, name := range []string{"db-entry.sh", "db-entry.nft"} {
		if err := os.WriteFile(filepath.Join(h.remote, "infra/staging/edge", name), []byte(committed+name), 0o644); err != nil {
			h.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(installed+name), 0o644); err != nil {
			h.t.Fatal(err)
		}
	}
	applied := filepath.Join(dir, "applied")
	apply := filepath.Join(dir, "apply")
	applyScript := fmt.Sprintf("#!/usr/bin/env bash\npwd >> %q\nexit %s\n", applied, applyExit)
	if err := os.WriteFile(apply, []byte(applyScript), 0o755); err != nil {
		h.t.Fatal(err)
	}
	h.extraEnv = append(h.extraEnv, "DEPLOY_DB_ENTRY_DIR="+dir, "DEPLOY_DB_ENTRY_APPLY_CMD="+apply)
	return applied
}

// The public database entry was set up only by `task staging:edge`, which the nightly rebuild
// runs and a deploy did not, so a change to it waited for 06:00 while the platform it routes to
// changed at once (loop-databases#5). A deploy applies the commit's entry when it changed.
func TestStagingDeployAppliesTheCommitsDatabaseEntryWhenItChanged(t *testing.T) {
	h := newDeployHarness(t)
	applied := h.dbEntrySetup("new entry ", "old entry ", "0")
	sha := h.commit(stagingPins + "# the database entry changed\n")
	h.artifactsRun("completed", "success")

	out, err := h.deploy()

	if err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	if got := appliedFiles(t, applied); len(got) != 1 || !strings.HasSuffix(got[0], "/checkout") {
		t.Errorf("applied from %v, want once from the checkout\n%s", got, out)
	}
	if got := h.validatedCommits(); len(got) != 1 || got[0] != sha {
		t.Errorf("validated %v, want %s", got, sha)
	}
}

func TestStagingDeployLeavesTheDatabaseEntryAloneWhenItDidNotChange(t *testing.T) {
	h := newDeployHarness(t)
	applied := h.dbEntrySetup("same entry ", "same entry ", "0")
	h.commit(stagingPins + "# nothing on the database entry\n")
	h.artifactsRun("completed", "success")

	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	if got := appliedFiles(t, applied); len(got) != 0 {
		t.Errorf("applied %v, but the entry is the installed one", got)
	}
}

func TestStagingDeployFailsWhenTheDatabaseEntryDoesNotApply(t *testing.T) {
	h := newDeployHarness(t)
	h.dbEntrySetup("broken entry ", "old entry ", "1")
	h.commit(stagingPins + "# a broken database entry\n")
	h.artifactsRun("completed", "success")

	out, err := h.deploy()

	if err == nil {
		t.Fatalf("a database entry that did not apply exited 0\n%s", out)
	}
	if !strings.Contains(out, "database entry") {
		t.Errorf("the error does not name the database entry: %s", out)
	}
	if got := strings.Join(h.github.contexts(), ","); got != "staging/deploy=pending,staging/deploy=failure" {
		t.Errorf("statuses %s, want pending then failure", got)
	}
	if got := h.validatedCommits(); len(got) != 0 {
		t.Errorf("validated %v with the database entry not applied", got)
	}
}

// The nightly rebuild and the alarms run the copies `task staging:nightly` installed, and only
// that task updated them, so a fix to rebuild.sh or alarm.sh reached the host when someone
// remembered to run it (#295). A deploy now installs the commit's copies of the host scripts.
func TestStagingDeployInstallsTheCommitsHostScripts(t *testing.T) {
	h := newDeployHarness(t)
	// github-token.sh is new to a host whose copies predate the staging GitHub App: the
	// installed alarm.sh calls it from beside itself.
	hostScripts := []string{"github-token.sh", "rebuild.sh", "alarm.sh", "validate-deployed.sh"}
	installed := t.TempDir()
	for _, name := range []string{"rebuild.sh", "alarm.sh"} {
		if err := os.WriteFile(filepath.Join(installed, name), []byte("#!/usr/bin/env bash\n# installed by hand\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(h.remote, "infra/staging"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range hostScripts {
		body := fmt.Sprintf("#!/usr/bin/env bash\n# %s from the commit\n", name)
		if err := os.WriteFile(filepath.Join(h.remote, "infra/staging", name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h.commit(stagingPins + "# the host scripts changed\n")
	h.artifactsRun("completed", "success")
	h.extraEnv = append(h.extraEnv, "DEPLOY_HOST_SCRIPTS_DIR="+installed)

	out, err := h.deploy()

	if err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	for _, name := range hostScripts {
		path := filepath.Join(installed, name)
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("# %s from the commit", name); !strings.Contains(string(got), want) {
			t.Errorf("installed %s is %q, want the commit's copy\n%s", name, got, out)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm()&0o111 == 0 {
			t.Errorf("installed %s is not executable: %v", name, err)
		}
	}
}

// edgeCASetup writes the CA the edge trusts and the emulator's current one, and returns the file
// the fake edge setup records its runs in. The deploy runs DEPLOY_EDGE_SETUP_CMD when the two
// differ, which exits setupExit.
func (h *deployHarness) edgeCASetup(edgeCA, emulatorCA, setupExit string) string {
	h.t.Helper()
	dir := h.t.TempDir()
	edge, emulator := filepath.Join(dir, "edge-ca.pem"), filepath.Join(dir, "emulator-ca.pem")
	if err := os.WriteFile(edge, []byte(edgeCA), 0o644); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(emulator, []byte(emulatorCA), 0o644); err != nil {
		h.t.Fatal(err)
	}
	ran := filepath.Join(dir, "ran")
	setup := filepath.Join(dir, "setup")
	if err := os.WriteFile(setup, []byte(fmt.Sprintf("#!/usr/bin/env bash\npwd >> %q\nexit %s\n", ran, setupExit)), 0o755); err != nil {
		h.t.Fatal(err)
	}
	h.extraEnv = append(h.extraEnv, "DEPLOY_EDGE_ORIGIN_CA="+edge, "DEPLOY_EMULATOR_CA="+emulator, "DEPLOY_EDGE_SETUP_CMD="+setup)
	return ran
}

// The edge on the host trusts a copy of the AWS emulator's CA, and only `task staging:edge`
// refreshes it, with the route token, the cells' origins and the load balancer it proxies to.
// The nightly rebuild runs that task after the platform; on 2026-12-08 the platform of the
// rebuild failed (#382), the edge kept yesterday's CA, and every page of staging answered 502
// for the whole day while each deploy reported success. A CA that differs from the emulator's
// means the emulator was rebuilt after the edge was set up, so the deploy sets the edge up again.
func TestStagingDeploySetsTheEdgeUpAgainWhenTheEmulatorWasRebuiltAfterIt(t *testing.T) {
	h := newDeployHarness(t)
	ran := h.edgeCASetup("yesterday's CA", "today's CA", "0")
	sha := h.commit(stagingPins + "# a deploy after a rebuild whose edge step never ran\n")
	h.artifactsRun("completed", "success")

	out, err := h.deploy()

	if err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	if got := appliedFiles(t, ran); len(got) != 1 || !strings.HasSuffix(got[0], "/checkout") {
		t.Errorf("set the edge up from %v, want once from the checkout\n%s", got, out)
	}
	if got := h.validatedCommits(); len(got) != 1 || got[0] != sha {
		t.Errorf("validated %v, want %s", got, sha)
	}
}

func TestStagingDeployLeavesTheEdgeAloneWhenItTrustsTheEmulatorsCA(t *testing.T) {
	h := newDeployHarness(t)
	ran := h.edgeCASetup("today's CA", "today's CA", "0")
	h.commit(stagingPins + "# an edge set up after the last rebuild\n")
	h.artifactsRun("completed", "success")

	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	if got := appliedFiles(t, ran); len(got) != 0 {
		t.Errorf("set the edge up %v, but it trusts the emulator's CA", got)
	}
}

func TestStagingDeployFailsWhenTheEdgeCannotBeSetUpAgain(t *testing.T) {
	h := newDeployHarness(t)
	h.edgeCASetup("yesterday's CA", "today's CA", "1")
	h.commit(stagingPins + "# an edge that cannot be set up\n")
	h.artifactsRun("completed", "success")

	out, err := h.deploy()

	if err == nil {
		t.Fatalf("an edge that could not be set up exited 0\n%s", out)
	}
	if !strings.Contains(out, "edge") {
		t.Errorf("the error does not name the edge: %s", out)
	}
	if got := strings.Join(h.github.contexts(), ","); got != "staging/deploy=pending,staging/deploy=failure" {
		t.Errorf("statuses %s, want pending then failure", got)
	}
	if got := h.validatedCommits(); len(got) != 0 {
		t.Errorf("validated %v with an edge that trusts a stale CA", got)
	}
}

// Every line of the deploy log carries the time it was written, so the log says which
// sync or step of staging:platform a seven minute deploy spends its time in.
func TestStagingDeployTimesEveryLineOfItsLog(t *testing.T) {
	h := newDeployHarness(t)
	sha := h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	h.platformOutput = "Release \"loop-runtime-api\" has been upgraded."

	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}

	data, err := os.ReadFile(filepath.Join(h.state, "logs", sha+".log"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	stamped := regexp.MustCompile(`^\d{2}:\d{2}:\d{2} `)
	for _, line := range lines {
		if !stamped.MatchString(line) {
			t.Errorf("a deploy log line carries no time: %q", line)
		}
	}
	if !strings.Contains(string(data), " Release \"loop-runtime-api\" has been upgraded.") {
		t.Errorf("the platform's output is missing from the deploy log:\n%s", data)
	}
}

// The validation runs in a unit of its own, with a time limit of its own (#1123): a deploy that
// succeeded hands its commit over and starts that unit, and no timer starts it, so no commit is
// validated without its deploy.
func TestStagingDeployHandsItsCommitToTheValidationUnit(t *testing.T) {
	h := newDeployHarness(t)
	if err := os.MkdirAll(filepath.Join(h.remote, "infra/staging"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.remote, "infra/staging/validate.sh"), []byte("#!/usr/bin/env bash\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sha := h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	started := filepath.Join(t.TempDir(), "systemctl")
	systemctl := filepath.Join(t.TempDir(), "fake-systemctl")
	if err := os.WriteFile(systemctl, []byte(fmt.Sprintf("#!/usr/bin/env bash\necho \"$*\" >> %q\n", started)), 0o755); err != nil {
		t.Fatal(err)
	}
	h.extraEnv = append(h.extraEnv, "DEPLOY_VALIDATE_CMD=", "DEPLOY_SYSTEMCTL="+systemctl)

	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}

	if got := strings.TrimSpace(readOrEmpty(started)); got != "start --no-block loop-runtime-staging-validate.service" {
		t.Errorf("systemctl was called with %q, want the validation unit started without waiting", got)
	}
	if got := strings.TrimSpace(readOrEmpty(filepath.Join(h.state, "validate-next"))); got != sha {
		t.Errorf("the commit handed to the validation is %q, want the deployed %s", got, sha)
	}
	if got := h.validatedCommits(); len(got) != 0 {
		t.Errorf("the deploy validated %v itself", got)
	}
}

func TestStagingDeployHandsNothingOverWhenThePlatformFails(t *testing.T) {
	h := newDeployHarness(t)
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	h.exitCode = "3"
	systemctl := filepath.Join(t.TempDir(), "fake-systemctl")
	if err := os.WriteFile(systemctl, []byte("#!/usr/bin/env bash\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.extraEnv = append(h.extraEnv, "DEPLOY_VALIDATE_CMD=", "DEPLOY_SYSTEMCTL="+systemctl)

	_, _ = h.deploy()

	if _, err := os.Stat(filepath.Join(h.state, "validate-next")); !os.IsNotExist(err) {
		t.Errorf("a failed deploy handed a commit to the validation: %v", err)
	}
}

// A deployed head whose validation never posted staging/validate (the rebuild took the lock
// before the validation unit, or the unit could not start) is not left that way in silence: the
// next run of the timer hands it to its validation again, without deploying it again (#1123).
func TestStagingDeployStartsTheMissingValidationOfTheDeployedHead(t *testing.T) {
	h := newDeployHarness(t)
	sha := h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")

	for range 2 {
		if out, err := h.deploy(); err != nil {
			t.Fatalf("deploy failed: %v\n%s", err, out)
		}
	}

	if got := h.validatedCommits(); len(got) != 2 || got[1] != sha {
		t.Errorf("validated %v, want %s handed over again by the second run", got, sha)
	}
	if calls := h.deployedTags(); len(calls) != 1 {
		t.Errorf("the platform ran %d times, want 1: only the validation was missing", len(calls))
	}
}

func TestStagingDeployLeavesAHeadWithAValidateStatusAlone(t *testing.T) {
	for _, state := range []string{"pending", "success", "failure", "error"} {
		h := newDeployHarness(t)
		sha := h.commit(stagingPins + "# change\n")
		h.artifactsRun("completed", "success")
		if out, err := h.deploy(); err != nil {
			t.Fatalf("deploy failed: %v\n%s", err, out)
		}
		h.github.post(sha, "staging/validate", state)

		if out, err := h.deploy(); err != nil {
			t.Fatalf("second run failed: %v\n%s", err, out)
		}

		if got := h.validatedCommits(); len(got) != 1 {
			t.Errorf("staging/validate %s: validated %d times, want once", state, len(got))
		}
	}
}

func TestStagingDeployDoesNotValidateAHeadWhoseDeployFailed(t *testing.T) {
	h := newDeployHarness(t)
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	h.exitCode = "3"
	_, _ = h.deploy()

	_, _ = h.deploy()

	if got := h.validatedCommits(); len(got) != 0 {
		t.Errorf("validated %v, a commit whose deploy failed", got)
	}
}

// A commit with more statuses than one page holds still has its staging/validate seen: it is not
// handed to its validation a second time.
func TestStagingDeploySeesTheValidateStatusBehindManyOthers(t *testing.T) {
	h := newDeployHarness(t)
	sha := h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	h.github.post(sha, "staging/validate", "success")
	for i := range 120 {
		h.github.post(sha, fmt.Sprintf("other/%d", i), "success")
	}
	// A staging/deploy newer than all of them, as a deploy re-run by hand posts.
	h.github.post(sha, "staging/deploy", "success")

	if out, err := h.deploy(); err != nil {
		t.Fatalf("second run failed: %v\n%s", err, out)
	}

	if got := h.validatedCommits(); len(got) != 1 {
		t.Errorf("validated %d times, want once: the staging/validate status was not seen", len(got))
	}
}

// A validation unit that does not start fails the run, saying so: the commit would otherwise wait
// for a validation nobody runs.
func TestStagingDeployFailsWhenTheValidationUnitDoesNotStart(t *testing.T) {
	h := newDeployHarness(t)
	if err := os.MkdirAll(filepath.Join(h.remote, "infra/staging"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.remote, "infra/staging/validate.sh"), []byte("#!/usr/bin/env bash\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	systemctl := filepath.Join(t.TempDir(), "fake-systemctl")
	if err := os.WriteFile(systemctl, []byte("#!/usr/bin/env bash\necho 'Failed to start unit' >&2\nexit 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.extraEnv = append(h.extraEnv, "DEPLOY_VALIDATE_CMD=", "DEPLOY_SYSTEMCTL="+systemctl)

	out, err := h.deploy()

	if err == nil {
		t.Fatalf("a validation unit that did not start left the run green:\n%s", out)
	}
	if strings.Contains(out, "handed to loop-runtime-staging-validate.service") {
		t.Errorf("the run says the commit was handed over:\n%s", out)
	}
}

// The timer runs the copy of deploy.sh installed on the host, and that copy checks a handled
// head for a missing validation before it hands over to the commit's own script. A deploy
// installs the commit's deploy.sh, so the next run of the timer has that check.
func TestStagingDeployInstallsTheCommitsOwnDeployScript(t *testing.T) {
	h := newDeployHarness(t)
	installed := t.TempDir()
	if err := os.WriteFile(filepath.Join(installed, "deploy.sh"), []byte("#!/usr/bin/env bash\n# an older copy\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(h.remote, "infra/staging"), 0o755); err != nil {
		t.Fatal(err)
	}
	own, err := os.ReadFile(filepath.Join(repoRoot(), "infra/staging/deploy.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.remote, "infra/staging/deploy.sh"), own, 0o755); err != nil {
		t.Fatal(err)
	}
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	h.extraEnv = append(h.extraEnv, "DEPLOY_HOST_SCRIPTS_DIR="+installed)

	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}

	if got := readOrEmpty(filepath.Join(installed, "deploy.sh")); got != string(own) {
		t.Errorf("the installed deploy.sh is not the commit's:\n%s", got)
	}
}

// The statuses of an answer that cannot be read are a failure of the run, not a head that needs
// nothing: a run that read nothing cannot say the validation is not missing.
func TestStagingDeployFailsWhenTheStatusesCannotBeRead(t *testing.T) {
	for _, answer := range []string{`[]`, `{"total_count":1,"statuses":[1]}`, `{"total_count":1,"statuses":"none"}`} {
		h := newDeployHarness(t)
		h.commit(stagingPins + "# change\n")
		h.artifactsRun("completed", "success")
		if out, err := h.deploy(); err != nil {
			t.Fatalf("deploy failed: %v\n%s", err, out)
		}
		h.github.mu.Lock()
		h.github.statusAnswer = answer
		h.github.mu.Unlock()

		out, err := h.deploy()

		if err == nil {
			t.Errorf("%s: a run that could not read the statuses passed:\n%s", answer, out)
		} else if !strings.Contains(out, "statuses") {
			t.Errorf("%s: the failure does not say the statuses could not be read:\n%s", answer, out)
		}
	}
}

// resolverSetup gives the commit an edge resolver script and the host the resolver unit when
// unitInstalled, and returns the files the fake resolver command and the fake edge setup record
// their runs in. The resolver command exits resolverExit.
func (h *deployHarness) resolverSetup(unitInstalled bool, resolverExit string) (string, string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Join(h.remote, "infra/staging/edge"), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.remote, "infra/staging/edge/resolver.sh"), []byte("#!/usr/bin/env bash\n"), 0o755); err != nil {
		h.t.Fatal(err)
	}
	dir := h.t.TempDir()
	unit := filepath.Join(dir, "loop-runtime-edge-resolver.service")
	if unitInstalled {
		if err := os.WriteFile(unit, []byte("[Service]\n"), 0o644); err != nil {
			h.t.Fatal(err)
		}
	}
	resolverRan, setupRan := filepath.Join(dir, "resolver-ran"), filepath.Join(dir, "setup-ran")
	resolver, setup := filepath.Join(dir, "resolver"), filepath.Join(dir, "setup")
	if err := os.WriteFile(resolver, []byte(fmt.Sprintf("#!/usr/bin/env bash\necho \"$1\" >> %q\nexit %s\n", resolverRan, resolverExit)), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(setup, []byte(fmt.Sprintf("#!/usr/bin/env bash\npwd >> %q\n", setupRan)), 0o755); err != nil {
		h.t.Fatal(err)
	}
	h.extraEnv = append(h.extraEnv, "DEPLOY_EDGE_RESOLVER_UNIT="+unit, "DEPLOY_EDGE_RESOLVER_CMD="+resolver, "DEPLOY_EDGE_SETUP_CMD="+setup)
	return resolverRan, setupRan
}

// The edge's Caddyfile asks the edge resolver which cell serves a custom domain (#1632), and the
// resolver's code ships with the commit: every deploy runs the commit's resolver.
func TestStagingDeployRunsTheCommitsEdgeResolver(t *testing.T) {
	h := newDeployHarness(t)
	resolverRan, setupRan := h.resolverSetup(true, "0")
	sha := h.commit(stagingPins + "# the resolver changed\n")
	h.artifactsRun("completed", "success")

	out, err := h.deploy()

	if err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	if got := appliedFiles(t, resolverRan); len(got) != 1 || !strings.HasSuffix(got[0], "/checkout") {
		t.Errorf("ran the resolver with %v, want the checkout once\n%s", got, out)
	}
	if got := appliedFiles(t, setupRan); len(got) != 0 {
		t.Errorf("set the edge up %v, but it has its resolver", got)
	}
	if got := h.validatedCommits(); len(got) != 1 || got[0] != sha {
		t.Errorf("validated %v, want %s", got, sha)
	}
}

// Only `task staging:edge` writes the resolver's environment and points Caddy at it. An edge
// set up before the resolver existed is set up again, as one that trusts a stale CA is.
func TestStagingDeploySetsUpAnEdgeThatHasNoResolver(t *testing.T) {
	h := newDeployHarness(t)
	_, setupRan := h.resolverSetup(false, "0")
	h.commit(stagingPins + "# the first commit with the resolver\n")
	h.artifactsRun("completed", "success")

	out, err := h.deploy()

	if err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	if got := appliedFiles(t, setupRan); len(got) != 1 || !strings.HasSuffix(got[0], "/checkout") {
		t.Errorf("set the edge up from %v, want once from the checkout\n%s", got, out)
	}
}

// A resolver that cannot read the routes store refuses every custom domain: the deploy fails
// and the commit is not validated.
func TestStagingDeployFailsWhenTheEdgeResolverDoesNotStart(t *testing.T) {
	h := newDeployHarness(t)
	h.resolverSetup(true, "1")
	h.commit(stagingPins + "# a resolver that cannot read the store\n")
	h.artifactsRun("completed", "success")

	out, err := h.deploy()

	if err == nil {
		t.Fatalf("a resolver that did not start exited 0\n%s", out)
	}
	if !strings.Contains(out, "edge resolver") {
		t.Errorf("the error does not name the edge resolver: %s", out)
	}
	if got := strings.Join(h.github.contexts(), ","); got != "staging/deploy=pending,staging/deploy=failure" {
		t.Errorf("statuses %s, want pending then failure", got)
	}
	if got := h.validatedCommits(); len(got) != 0 {
		t.Errorf("validated %v with an edge resolver that did not start", got)
	}
}

// A build found by a deploy that then failed is remembered past the search depth. From
// 2026-12-27 on, every deploy after the loop-edge chart began running the edge resolver
// failed, so the pins of the last good deploy stayed in images.json. Once develop moved
// more than DEPLOY_PIN_SEARCH_DEPTH commits past the only loopedge build with the resolver,
// no deploy found it again, and each one ran a loopedge from before the resolver.
func TestStagingDeployRemembersABuildPastTheSearchDepthWhoseDeployFailed(t *testing.T) {
	h := newDeployHarness(t)
	h.extraEnv = append(h.extraEnv, "DEPLOY_PIN_SEARCH_DEPTH=2")
	built := h.commit(stagingPins + "# builds the api\n")
	h.artifactsRun("completed", "success")
	h.github.published["loopruntime-api:develop-"+built[:7]] = true
	h.exitCode = "1"
	if out, err := h.deploy(); err == nil {
		t.Fatalf("the platform failed and the deploy passed\n%s", out)
	}
	for i := range 3 {
		h.commit(stagingPins + fmt.Sprintf("# builds nothing %d\n", i))
	}
	h.exitCode = "0"

	if out, err := h.deploy(); err != nil {
		t.Fatalf("second deploy failed: %v\n%s", err, out)
	}

	calls := h.deployedTags()
	if got := calls[len(calls)-1]["loopruntime-api"]; got != "develop-"+built[:7] {
		t.Errorf("loopruntime-api deployed as %q, want develop-%s, the build the failed deploy found", got, built[:7])
	}
}

// A git pin newer than the running build wins when no newer build lies within the search
// depth, so a pull request that moves the pin in staging.yaml brings a stuck image forward.
func TestStagingDeployTakesAGitPinNewerThanTheRunningBuild(t *testing.T) {
	h := newDeployHarness(t)
	h.extraEnv = append(h.extraEnv, "DEPLOY_PIN_SEARCH_DEPTH=2")
	running := h.commit(stagingPins + "# builds the api\n")
	h.artifactsRun("completed", "success")
	h.github.published["loopruntime-api:develop-"+running[:7]] = true
	if out, err := h.deploy(); err != nil {
		t.Fatalf("first deploy failed: %v\n%s", err, out)
	}
	newer := h.commit(stagingPins + "# builds the api again\n")
	h.github.published["loopruntime-api:develop-"+newer[:7]] = true
	for i := range 3 {
		h.commit(stagingPins + fmt.Sprintf("# builds nothing %d\n", i))
	}
	h.commit(strings.Replace(stagingPins, `loopruntime-api: "develop-1111111"`, `loopruntime-api: "develop-`+newer[:7]+`"`, 1))

	if out, err := h.deploy(); err != nil {
		t.Fatalf("second deploy failed: %v\n%s", err, out)
	}

	calls := h.deployedTags()
	if got := calls[len(calls)-1]["loopruntime-api"]; got != "develop-"+newer[:7] {
		t.Errorf("loopruntime-api deployed as %q, want develop-%s, the git pin newer than the running build", got, newer[:7])
	}
}

// A git pin older than the running build does not take it back.
func TestStagingDeployKeepsTheRunningBuildOverAnOlderGitPin(t *testing.T) {
	h := newDeployHarness(t)
	h.extraEnv = append(h.extraEnv, "DEPLOY_PIN_SEARCH_DEPTH=2")
	older := h.commit(stagingPins + "# an older build\n")
	running := h.commit(stagingPins + "# builds the api\n")
	h.artifactsRun("completed", "success")
	h.github.published["loopruntime-api:develop-"+running[:7]] = true
	if out, err := h.deploy(); err != nil {
		t.Fatalf("first deploy failed: %v\n%s", err, out)
	}
	for i := range 3 {
		h.commit(stagingPins + fmt.Sprintf("# builds nothing %d\n", i))
	}
	h.commit(strings.Replace(stagingPins, `loopruntime-api: "develop-1111111"`, `loopruntime-api: "develop-`+older[:7]+`"`, 1))

	if out, err := h.deploy(); err != nil {
		t.Fatalf("second deploy failed: %v\n%s", err, out)
	}

	calls := h.deployedTags()
	if got := calls[len(calls)-1]["loopruntime-api"]; got != "develop-"+running[:7] {
		t.Errorf("loopruntime-api deployed as %q, want the running develop-%s", got, running[:7])
	}
}

// The pin search read the registry one tag at a time, with a new pull token for each: 261
// reads and about two minutes of every staging deploy of 2026-12-28, before the platform
// task started. Each image now gets one token, and the reads run side by side, at most
// DEPLOY_PIN_SEARCH_JOBS at once (#1853).
func pinSearchHarness(t *testing.T, commits int) (*deployHarness, []string) {
	t.Helper()
	h := newDeployHarness(t)
	var shas []string
	for i := 0; i < commits; i++ {
		shas = append(shas, h.commit(stagingPins+fmt.Sprintf("# commit %d\n", i)))
	}
	h.artifactsRun("completed", "success")
	return h, shas
}

func TestStagingDeployAsksForOnePullTokenPerImage(t *testing.T) {
	h, _ := pinSearchHarness(t, 6)
	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	// stagingPins names two engine images, loopruntime-api and loopruntime-minio, and neither
	// has a build in the six commits, so each tag of each was read.
	if h.github.tokens != 2 {
		t.Errorf("the pin search asked for %d pull tokens, want 2, one per engine image", h.github.tokens)
	}
}

func TestStagingDeployReadsTheRegistryInParallelUpToItsLimit(t *testing.T) {
	h, shas := pinSearchHarness(t, 8)
	for _, sha := range shas {
		h.github.headDelay["loopruntime-api:develop-"+sha[:7]] = 150 * time.Millisecond
		h.github.headDelay["loopruntime-minio:develop-"+sha[:7]] = 150 * time.Millisecond
	}
	h.extraEnv = append(h.extraEnv, "DEPLOY_PIN_SEARCH_JOBS=4")
	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	if got := h.github.maxInflight; got < 2 || got > 4 {
		t.Errorf("at most %d manifest reads were open at once, want between 2 and DEPLOY_PIN_SEARCH_JOBS=4", got)
	}
}

// The newest build wins even when the registry answers for an older one first.
func TestStagingDeployPinsTheNewestBuildWhateverOrderTheAnswersCameIn(t *testing.T) {
	h, shas := pinSearchHarness(t, 5)
	older, newer := shas[1], shas[3]
	h.github.published["loopruntime-api:develop-"+older[:7]] = true
	h.github.published["loopruntime-api:develop-"+newer[:7]] = true
	h.github.headDelay["loopruntime-api:develop-"+newer[:7]] = 300 * time.Millisecond
	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	if got := h.deployedTags()[0]["loopruntime-api"]; got != "develop-"+newer[:7] {
		t.Errorf("loopruntime-api deployed as %q, want the newest build develop-%s", got, newer[:7])
	}
}
