// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The `sample` project of the journeys j06 to j25: the fixture repository on GitHub,
// connected through the staging GitHub App and deployed on push, the way a customer's
// repository is (#414). infra/validate/validate.sh binds the App's installation to the
// validation tenant before the suite runs; everything after that goes through the API.

const (
	// SampleProject is the project the fixture repository deploys to.
	SampleProject = "sample"
	// SampleApp is the one app of the fixture's loopscale.yaml.
	SampleApp = "app"
	// SampleBranch is the branch a push to deploys `sample`.
	SampleBranch = "main"

	// FixtureRepoEnv names the fixture repository, owner/name.
	FixtureRepoEnv = "LOOP_RUNTIME_DOGFOOD_FIXTURE_REPO"
	// FixtureRemoteEnv names the server the fixture is cloned from and pushed to, as an
	// ssh:// address. GitHub also answers SSH on port 443 of ssh.github.com, for a machine
	// with no way out on port 22.
	FixtureRemoteEnv = "LOOP_RUNTIME_DOGFOOD_FIXTURE_REMOTE"
	// IdentityEmailEnv names the validation identity's address.
	IdentityEmailEnv = "LOOP_RUNTIME_DOGFOOD_IDENTITY_EMAIL"
	// FixtureKeyFileEnv names the file of the deploy key that can push to the fixture.
	FixtureKeyFileEnv = "LOOP_RUNTIME_DOGFOOD_FIXTURE_KEY_FILE"
	// FixturePreviewPREnv names the number of the fixture's pull request that stays
	// open, whose branch the preview journey pushes to.
	FixturePreviewPREnv = "LOOP_RUNTIME_DOGFOOD_FIXTURE_PREVIEW_PR"

	// fixtureMarkerFile is the file each pushed commit rewrites, so every push is a new
	// commit with a new source.
	fixtureMarkerFile = "validate-run.txt"

	// sampleDeployBudget bounds a deploy of the fixture: a clone, a build of a Node app
	// without dependencies and a rollout. A first build on a fresh staging took about as
	// long as the app lifecycle journey's first build.
	sampleDeployBudget = 15 * time.Minute
	// samplePoll is the pace of the waits on a deploy of the fixture. At 2 s (e7ac663 and
	// 7061e8b) the staging host ran out of memory and IO in every validate, so it stays at
	// 10 s until that is understood.
	samplePoll = 10 * time.Second
)

// Fixture is the fixture repository and what the journeys push to it with.
type Fixture struct {
	Repo      string
	KeyFile   string
	PreviewPR int
	// Remote is the server of Repo, such as ssh://git@github.com, and AuthorEmail who the
	// commits are from.
	Remote, AuthorEmail string
	// PreviewBranch is the head branch of the pull request PreviewPR.
	PreviewBranch string
}

// LoadFixture reads the fixture from the environment validate.sh sets.
func LoadFixture() (Fixture, error) {
	f := Fixture{Repo: os.Getenv(FixtureRepoEnv), KeyFile: os.Getenv(FixtureKeyFileEnv),
		Remote: os.Getenv(FixtureRemoteEnv), AuthorEmail: os.Getenv(IdentityEmailEnv), PreviewBranch: "preview"}
	if f.Repo == "" || !strings.Contains(f.Repo, "/") {
		return Fixture{}, fmt.Errorf("%s is %q: it must name the fixture repository as owner/name", FixtureRepoEnv, f.Repo)
	}
	if f.KeyFile == "" {
		return Fixture{}, fmt.Errorf("%s is not set: the journeys push to the fixture with that deploy key", FixtureKeyFileEnv)
	}
	if _, err := os.Stat(f.KeyFile); err != nil {
		return Fixture{}, fmt.Errorf("the fixture's deploy key: %w", err)
	}
	if !strings.HasPrefix(f.Remote, "ssh://") {
		return Fixture{}, fmt.Errorf("%s is %q: it must be the ssh:// address of the fixture's server", FixtureRemoteEnv, f.Remote)
	}
	if !strings.Contains(f.AuthorEmail, "@") {
		return Fixture{}, fmt.Errorf("%s is %q: it must be the address the fixture's commits are from", IdentityEmailEnv, f.AuthorEmail)
	}
	pr, err := strconv.Atoi(os.Getenv(FixturePreviewPREnv))
	if err != nil || pr <= 0 {
		return Fixture{}, fmt.Errorf("%s is %q: it must be the number of the fixture's open pull request", FixturePreviewPREnv, os.Getenv(FixturePreviewPREnv))
	}
	f.PreviewPR = pr
	return f, nil
}

// PushFixtureCommit pushes one commit to branch of the fixture, which rewrites
// validate-run.txt with marker, and returns its SHA. git runs with the deploy key alone,
// in a temporary clone it removes.
func PushFixtureCommit(ctx context.Context, f Fixture, branch, marker string) (string, error) {
	dir, err := os.MkdirTemp("", "fixture-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	git := fixtureGit(ctx, f, dir)
	if _, err := git("clone", "--quiet", "--depth=1", "--branch", branch, f.Remote+"/"+f.Repo+".git", "."); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, fixtureMarkerFile), []byte(marker+"\n"), 0o644); err != nil {
		return "", err
	}
	if _, err := git("add", fixtureMarkerFile); err != nil {
		return "", err
	}
	if _, err := git("commit", "--quiet", "-m", "Validation run "+marker); err != nil {
		return "", err
	}
	if _, err := git("push", "--quiet", "origin", "HEAD:"+branch); err != nil {
		return "", err
	}
	return git("rev-parse", "HEAD")
}

// PushFixtureBranch creates branch on the fixture from base, with files written over
// base's tree in one commit, and returns the commit. A branch of that name is replaced.
// DeleteFixtureBranch removes it.
func PushFixtureBranch(ctx context.Context, f Fixture, base, branch string, files map[string]string) (string, error) {
	dir, err := os.MkdirTemp("", "fixture-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	git := fixtureGit(ctx, f, dir)
	if _, err := git("clone", "--quiet", "--depth=1", "--branch", base, f.Remote+"/"+f.Repo+".git", "."); err != nil {
		return "", err
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			return "", err
		}
		if _, err := git("add", name); err != nil {
			return "", err
		}
	}
	if _, err := git("commit", "--quiet", "-m", "Validation branch "+branch); err != nil {
		return "", err
	}
	if _, err := git("push", "--quiet", "--force", "origin", "HEAD:refs/heads/"+branch); err != nil {
		return "", err
	}
	return git("rev-parse", "HEAD")
}

// DeleteFixtureBranch removes branch from the fixture. A branch already gone is not
// an error.
func DeleteFixtureBranch(ctx context.Context, f Fixture, branch string) error {
	dir, err := os.MkdirTemp("", "fixture-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	git := fixtureGit(ctx, f, dir)
	if _, err := git("init", "--quiet"); err != nil {
		return err
	}
	out, err := git("ls-remote", "--heads", f.Remote+"/"+f.Repo+".git", branch)
	if err != nil || out == "" {
		return err
	}
	_, err = git("push", "--quiet", f.Remote+"/"+f.Repo+".git", ":refs/heads/"+branch)
	return err
}

// fixtureGit runs git in dir as the fixture's author, over SSH with its deploy key.
func fixtureGit(ctx context.Context, f Fixture, dir string) func(args ...string) (string, error) {
	author, _, _ := strings.Cut(f.AuthorEmail, "@")
	ssh := fmt.Sprintf("ssh -i %s -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new -o BatchMode=yes", f.KeyFile)
	return func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_SSH_COMMAND="+ssh,
			"GIT_AUTHOR_NAME="+author, "GIT_AUTHOR_EMAIL="+f.AuthorEmail,
			"GIT_COMMITTER_NAME="+author, "GIT_COMMITTER_EMAIL="+f.AuthorEmail)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, truncate(string(out), 400))
		}
		return strings.TrimSpace(string(out)), nil
	}
}

// Connection is a project's repository link (GET /api/v1/projects/{name}/connect).
type Connection struct {
	Connected      bool   `json:"connected"`
	Repo           string `json:"repo"`
	Branch         string `json:"branch"`
	AutoDeploy     bool   `json:"auto_deploy"`
	InstallationID int64  `json:"installation_id"`
}

// Connection reads the repository link of project. A project with none answers
// Connected false.
func (e *Engine) Connection(ctx context.Context, project string) (Connection, error) {
	var c Connection
	err := e.json(ctx, http.MethodGet, "/api/v1/projects/"+url.PathEscape(project)+"/connect", nil, nil, &c)
	if err != nil && strings.Contains(err.Error(), "HTTP 404") && strings.Contains(err.Error(), "NOT_CONNECTED") {
		return Connection{}, nil
	}
	return c, err
}

// FixtureInstallation returns the id of the App installation the tenant may use for
// the fixture's owner.
func (e *Engine) FixtureInstallation(ctx context.Context, f Fixture) (int64, error) {
	var list struct {
		Installations []struct {
			ID           int64  `json:"id"`
			AccountLogin string `json:"account_login"`
		} `json:"installations"`
	}
	if err := e.json(ctx, http.MethodGet, "/api/v1/integrations/github/installations", nil, nil, &list); err != nil {
		return 0, err
	}
	owner := strings.SplitN(f.Repo, "/", 2)[0]
	for _, inst := range list.Installations {
		if strings.EqualFold(inst.AccountLogin, owner) {
			return inst.ID, nil
		}
	}
	return 0, fmt.Errorf("the tenant has no verified installation for %s (it has %d); validate.sh binds it before the suite", owner, len(list.Installations))
}

// Connect links project to the fixture's branch with auto deploy on. The API then
// deploys the head of the branch.
func (e *Engine) Connect(ctx context.Context, project string, f Fixture, installation int64, branch string) error {
	body := map[string]any{"repo": f.Repo, "installation_id": installation, "branch": branch, "auto_deploy": true}
	return e.json(ctx, http.MethodPost, "/api/v1/projects/"+url.PathEscape(project)+"/connect", idempotencyKey(), body, nil)
}

// BuildSummary is one build of a project's list.
type BuildSummary struct {
	BuildID      string     `json:"build_id"`
	Status       string     `json:"status"`
	CommitSHA    string     `json:"commit_sha"`
	CreatedBy    string     `json:"created_by"`
	Error        string     `json:"error"`
	DeployStatus string     `json:"deploy_status"`
	Apps         []BuildApp `json:"apps"`
}

// BuildApp is one app of a build. ImageReused says the build delivered the image
// an earlier build of the same commit had built, so it ran no install or image step.
// Image is the reference, by digest, of the image the build's release recorded.
type BuildApp struct {
	Name        string `json:"name"`
	Image       string `json:"image"`
	ImageReused bool   `json:"image_reused"`
}

// Builds lists the latest builds of project in environment, newest first.
func (e *Engine) Builds(ctx context.Context, project, environment string, limit int) ([]BuildSummary, int, error) {
	var list struct {
		Builds []BuildSummary `json:"builds"`
		Total  int            `json:"total"`
	}
	path := fmt.Sprintf("/api/v1/projects/%s/builds?env=%s&limit=%d", url.PathEscape(project), url.QueryEscape(environment), limit)
	err := e.json(ctx, http.MethodGet, path, nil, nil, &list)
	return list.Builds, list.Total, err
}

// BuildOfCommit finds the build of sha among the latest builds of project.
func BuildOfCommit(builds []BuildSummary, sha string) (BuildSummary, bool) {
	for _, b := range builds {
		if b.CommitSHA == sha {
			return b, true
		}
	}
	return BuildSummary{}, false
}

// NewestBuildThatBuiltItsImage finds, among builds listed newest first, the newest
// build that succeeded and built the image of every app it lists.
func NewestBuildThatBuiltItsImage(builds []BuildSummary) (BuildSummary, bool) {
	for _, b := range builds {
		if BuildOutcome(b.Status) == "succeeded" && builtEveryImage(b) {
			return b, true
		}
	}
	return BuildSummary{}, false
}

func builtEveryImage(b BuildSummary) bool {
	if len(b.Apps) == 0 {
		return false
	}
	for _, app := range b.Apps {
		if app.ImageReused {
			return false
		}
	}
	return true
}

// WaitForCommitLive waits until a build of sha succeeded and its release is the active
// one of project in production, and returns that build. A failed build ends the wait.
func (e *Engine) WaitForCommitLive(ctx context.Context, project, sha string, timeout time.Duration) (BuildSummary, error) {
	var found BuildSummary
	err := WaitFor(ctx, "the deploy of "+shortSHA(sha), timeout, samplePoll, func(ctx context.Context) (bool, string) {
		builds, _, err := e.Builds(ctx, project, ProbeEnvironment, 20)
		if err != nil {
			return false, err.Error()
		}
		b, ok := BuildOfCommit(builds, sha)
		if !ok {
			return false, "no build of the commit yet"
		}
		found = b
		switch BuildOutcome(b.Status) {
		case "failed":
			return true, ""
		case "running":
			return false, "build " + b.BuildID + " is " + b.Status
		}
		status, err := e.Status(ctx, project, ProbeEnvironment)
		if err != nil {
			return false, err.Error()
		}
		if status.ActiveRelease == nil || status.ActiveRelease.BuildID != b.BuildID {
			return false, "build " + b.BuildID + " succeeded; its release is not the active one yet"
		}
		return true, ""
	})
	if err != nil {
		return found, err
	}
	if BuildOutcome(found.Status) == "failed" {
		return found, fmt.Errorf("build %s of %s ended %s: %s", found.BuildID, shortSHA(sha), found.Status, found.Error)
	}
	return found, nil
}

// EnsureSample leaves `sample` connected to the fixture's main branch with a release
// live in production, and returns its connection. A run that finds it so does nothing;
// otherwise it creates the project, connects it (the API deploys the branch's head) and
// waits for that deploy.
func (e *Engine) EnsureSample(ctx context.Context, f Fixture) (Connection, error) {
	if _, err := e.EnsureProject(ctx, SampleProject); err != nil {
		return Connection{}, fmt.Errorf("create %s: %w", SampleProject, err)
	}
	conn, err := e.Connection(ctx, SampleProject)
	if err != nil {
		return Connection{}, err
	}
	if conn.Connected && conn.Repo != f.Repo {
		return conn, fmt.Errorf("%s is connected to %s, not to the fixture %s", SampleProject, conn.Repo, f.Repo)
	}
	if !conn.Connected {
		installation, err := e.FixtureInstallation(ctx, f)
		if err != nil {
			return Connection{}, err
		}
		if err := e.Connect(ctx, SampleProject, f, installation, SampleBranch); err != nil {
			return Connection{}, fmt.Errorf("connect %s to %s: %w", SampleProject, f.Repo, err)
		}
		if conn, err = e.Connection(ctx, SampleProject); err != nil {
			return Connection{}, err
		}
	}
	status, err := e.Status(ctx, SampleProject, ProbeEnvironment)
	if err == nil && status.ActiveRelease != nil {
		return conn, nil
	}
	// No release live: wait for the deploy of whatever commit the connect (or an earlier
	// run's push) started, newest first.
	err = WaitFor(ctx, "the first deploy of "+SampleProject, sampleDeployBudget, samplePoll, func(ctx context.Context) (bool, string) {
		status, err := e.Status(ctx, SampleProject, ProbeEnvironment)
		if err != nil {
			return false, err.Error()
		}
		if status.ActiveRelease != nil {
			return true, ""
		}
		builds, _, err := e.Builds(ctx, SampleProject, ProbeEnvironment, 1)
		switch {
		case err != nil:
			return false, err.Error()
		case len(builds) == 0:
			return false, "no build yet"
		case BuildOutcome(builds[0].Status) == "failed":
			return true, ""
		default:
			return false, "build " + builds[0].BuildID + " is " + builds[0].Status
		}
	})
	if err != nil {
		return conn, err
	}
	if status, err = e.Status(ctx, SampleProject, ProbeEnvironment); err != nil {
		return conn, err
	}
	if status.ActiveRelease == nil {
		builds, _, _ := e.Builds(ctx, SampleProject, ProbeEnvironment, 1)
		if len(builds) > 0 {
			return conn, fmt.Errorf("the first deploy of %s failed: build %s ended %s: %s", SampleProject, builds[0].BuildID, builds[0].Status, builds[0].Error)
		}
		return conn, errors.New("the first deploy of " + SampleProject + " left no active release")
	}
	return conn, nil
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// StreamEventNames opens a server-sent event stream at path and returns its
// Content-Type and the names of the events that arrive until the server closes the
// stream, ctx ends or max events came. A stream that ends with ctx is not an error.
func (e *Engine) StreamEventNames(ctx context.Context, path string, max int) (string, []string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.base+path, nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+e.token)
	streaming := &http.Client{Transport: e.client.Transport}
	resp, err := streaming.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", nil, nil
		}
		return "", nil, fmt.Errorf("GET %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		return "", nil, fmt.Errorf("GET %s answered HTTP %d: %s", path, resp.StatusCode, truncate(string(raw), 400))
	}
	names := EventNames(resp.Body, max)
	return resp.Header.Get("Content-Type"), names, nil
}

// EventNames reads the `event:` lines of a server-sent event stream, up to max, until
// the stream ends.
func EventNames(stream io.Reader, max int) []string {
	var names []string
	scanner := bufio.NewScanner(stream)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() && len(names) < max {
		if name, ok := strings.CutPrefix(scanner.Text(), "event:"); ok {
			names = append(names, strings.TrimSpace(name))
		}
	}
	return names
}

// BuildLogLine is one line of a build's log (GET /api/v1/builds/{id}/logs).
type BuildLogLine struct {
	Step    string `json:"step"`
	Content string `json:"content"`
}

// BuildLog reads the log of a build.
func (e *Engine) BuildLog(ctx context.Context, buildID string) ([]BuildLogLine, error) {
	var answer struct {
		Entries []BuildLogLine `json:"entries"`
	}
	err := e.json(ctx, http.MethodGet, "/api/v1/builds/"+url.PathEscape(buildID)+"/logs", nil, nil, &answer)
	return answer.Entries, err
}

// Preview is one preview environment of a project.
type Preview struct {
	ID        string `json:"id"`
	PRNumber  int    `json:"pr_number"`
	Branch    string `json:"branch"`
	CommitSHA string `json:"commit_sha"`
	Status    string `json:"status"`
	URL       string `json:"url"`
	BuildID   string `json:"build_id"`
}

// Previews lists the preview environments of project.
func (e *Engine) Previews(ctx context.Context, project string) ([]Preview, error) {
	var list struct {
		Previews []Preview `json:"previews"`
	}
	err := e.json(ctx, http.MethodGet, "/api/v1/projects/"+url.PathEscape(project)+"/previews", nil, nil, &list)
	return list.Previews, err
}
