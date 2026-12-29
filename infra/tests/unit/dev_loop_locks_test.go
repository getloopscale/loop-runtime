// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// infra/staging/dev-loop.sh holds the staging platform lock shared and a lock per helm release
// exclusively. These tests run the script with real flock(1) locks in a scratch directory and
// stand-ins for curl, helm and kubectl: a round that holds its locks prints "locks held" and
// then sits in the kubectl stand-in, which sleeps, until the test ends it.

package unit

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// devLoopRepo is a repository standing for origin and for the deploy checkout: develop's head
// is base, the commit staging runs, and sha, the commit under test, is a branch on top of it.
type devLoopRepo struct {
	dir, base, sha string
}

func newDevLoopRepo(t *testing.T) devLoopRepo {
	t.Helper()
	r := devLoopRepo{dir: t.TempDir()}
	devLoopGit(t, r.dir, "init", "-q", "-b", "develop")
	devLoopGit(t, r.dir, "commit", "-q", "--allow-empty", "-m", "deployed")
	r.base = devLoopGit(t, r.dir, "rev-parse", "HEAD")
	devLoopGit(t, r.dir, "switch", "-q", "-c", "dev/test")
	devLoopGit(t, r.dir, "commit", "-q", "--allow-empty", "-m", "under test")
	r.sha = devLoopGit(t, r.dir, "rev-parse", "HEAD")
	devLoopGit(t, r.dir, "switch", "-q", "develop")
	return r
}

// advanceDevelop commits on develop past the commit staging runs and returns the new head.
func (r devLoopRepo) advanceDevelop(t *testing.T) string {
	t.Helper()
	devLoopGit(t, r.dir, "commit", "-q", "--allow-empty", "-m", "merged")
	return devLoopGit(t, r.dir, "rev-parse", "HEAD")
}

// env is what points dev-loop.sh at the repository and the deployer state.
func (r devLoopRepo) env(deployState string) []string {
	return []string{"DEV_LOOP_REPO=" + r.dir, "DEV_LOOP_DEPLOY_CHECKOUT=" + r.dir, "DEV_LOOP_DEPLOY_STATE=" + deployState}
}

// writeDevLoopGitHubStubs writes into dir a curl that answers the registry with a token and
// GitHub's combined status of any commit with the file validate-status.json of dir (by
// default, a staging/validate that succeeded), and the token command the round calls; it
// returns the environment entry pointing the round at that command.
func writeDevLoopGitHubStubs(t *testing.T, dir string) string {
	t.Helper()
	statusFile := filepath.Join(dir, "validate-status.json")
	stubs := map[string]string{
		"curl": "#!/bin/sh\ncase \"$*\" in *'/commits/'*'/status'*) cat " + statusFile + ";;\n" +
			"*) echo '{\"token\":\"t\"}';; esac\n",
		"github-token":         "#!/bin/sh\necho t\n",
		"validate-status.json": devLoopValidateStatus("success"),
	}
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return "DEV_LOOP_GITHUB_TOKEN_CMD=" + filepath.Join(dir, "github-token")
}

// devLoopValidateStatus is a combined status whose staging/validate is in the given state.
func devLoopValidateStatus(state string) string {
	return `{"total_count":2,"statuses":[{"context":"staging/deploy","state":"success"},{"context":"staging/validate","state":"` + state + `"}]}`
}

type devLoopHost struct {
	t        *testing.T
	lockDir  string
	stubPath string
	// The deployer's state (handled, failed-build, validate-next) and the repository.
	deployState string
	repo        devLoopRepo
	githubEnv   string
}

// git runs git in dir and returns its trimmed output.
func devLoopGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// handle records sha as the commit the deployer handled last.
func (h *devLoopHost) validateStatus(state string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.stubPath, "validate-status.json"), []byte(devLoopValidateStatus(state)), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *devLoopHost) handle(sha string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.deployState, "handled"), []byte(sha+"\n"), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func newDevLoopHost(t *testing.T) *devLoopHost {
	t.Helper()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Fatalf("flock(1) is needed to test the dev-loop locks: %v", err)
	}
	h := &devLoopHost{t: t, lockDir: t.TempDir(), stubPath: t.TempDir(), deployState: t.TempDir(), repo: newDevLoopRepo(t)}
	// By default develop's head is deployed and validated, so nothing of develop is due.
	h.handle(h.repo.base)
	h.githubEnv = writeDevLoopGitHubStubs(t, h.stubPath)
	stubs := map[string]string{
		// What runs after the locks first calls kubectl: holding there keeps the locks.
		"kubectl": "#!/bin/sh\nexec sleep 60\n",
		"helm":    "#!/bin/sh\nexit 1\n",
	}
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(h.stubPath, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

// round starts dev-loop.sh for one component, giving up on its locks after lockWait seconds.
func (h *devLoopHost) round(component string, lockWait int) (*exec.Cmd, *bytes.Buffer) {
	h.t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "staging", "dev-loop.sh"), h.repo.sha, "cli", component)
	// The rebuild's window twelve hours away, so the test passes at any time of day.
	window := time.Now().UTC().Add(12 * time.Hour).Format("15:04")
	cmd.Env = append(os.Environ(),
		"PATH="+h.stubPath+":"+os.Getenv("PATH"),
		"DEV_LOOP_LOCK_DIR="+h.lockDir,
		"DEV_LOOP_LOCK_WAIT_SECONDS="+fmt.Sprint(lockWait),
		"DEV_LOOP_REBUILD_WINDOW_UTC="+window,
		"DEV_LOOP_KENV=/nonexistent",
		"DEV_LOOP_JOURNEY_SECONDS=60",
	)
	cmd.Env = append(append(cmd.Env, h.repo.env(h.deployState)...), h.githubEnv)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() })
	return cmd, &out
}

// flock holds the platform lock with flock(1) in the given mode ("-s" or "-x") until the test
// ends; a holder that must wait first waits in the kernel, as deploy.sh and validate do.
func (h *devLoopHost) flock(mode string) {
	h.t.Helper()
	cmd := exec.Command("flock", mode, filepath.Join(h.lockDir, "loop-runtime-staging-platform.lock"), "sleep", "60")
	if err := cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
}

func waitFor(t *testing.T, out *bytes.Buffer, text string, within time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if strings.Contains(out.String(), text) {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// exitCode waits for a round that gave up and returns its exit status.
func exitCode(t *testing.T, cmd *exec.Cmd, within time.Duration) int {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if exit, ok := err.(*exec.ExitError); ok {
			return exit.ExitCode()
		}
		if err != nil {
			t.Fatal(err)
		}
		return 0
	case <-time.After(within):
		t.Fatalf("the round did not give up within %s", within)
		return -1
	}
}

// A second round on the release a round holds waits, and gives up when its wait ends.
func TestTwoDevRoundsOnOneReleaseRunOneAtATime(t *testing.T) {
	h := newDevLoopHost(t)
	_, first := h.round("api", 30)
	if !waitFor(t, first, "locks held", 10*time.Second) {
		t.Fatalf("the first round never held its locks:\n%s", first)
	}
	second, out := h.round("api", 2)
	if code := exitCode(t, second, 15*time.Second); code != 75 || strings.Contains(out.String(), "locks held") {
		t.Errorf("a second round on loop-runtime-api, while the first held it, exited %d:\n%s", code, out)
	}
}

// Rounds on different releases hold the platform lock together.
func TestDevRoundsOnDifferentReleasesRunTogether(t *testing.T) {
	h := newDevLoopHost(t)
	_, first := h.round("api", 30)
	if !waitFor(t, first, "locks held", 10*time.Second) {
		t.Fatalf("the first round never held its locks:\n%s", first)
	}
	_, second := h.round("tenant-operator", 30)
	if !waitFor(t, second, "locks held", 10*time.Second) {
		t.Errorf("a round on loop-runtime-tenant-operator waited for the round on loop-runtime-api:\n%s", second)
	}
}

// With a deploy, a validate or a rebuild waiting for the platform lock, a new round does not
// take it shared, although a shared holder runs, so the waiter is next.
func TestADevRoundLetsAWaitingExclusiveHolderGoFirst(t *testing.T) {
	h := newDevLoopHost(t)
	h.flock("-s")
	h.flock("-x")
	time.Sleep(500 * time.Millisecond) // the exclusive request reaches the kernel's wait list
	round, out := h.round("api", 2)
	if code := exitCode(t, round, 15*time.Second); code != 75 || strings.Contains(out.String(), "locks held") {
		t.Errorf("a round took the platform lock in front of a waiting exclusive holder (exit %d):\n%s", code, out)
	}
}

// Develop goes first: while its head has a deploy the deployer has not handled, or a deployed
// commit waits for its validation, a round does not take the platform lock. The deployer takes
// the lock with --nonblock and never waits in the kernel, so the exclusive waiter check alone
// let every round in front of it.
func TestADevRoundWaitsWhileDevelopHasADeployOrAValidationDue(t *testing.T) {
	for name, due := range map[string]func(h *devLoopHost){
		"deploy": func(h *devLoopHost) { h.repo.advanceDevelop(h.t) },
		"validation": func(h *devLoopHost) {
			_ = os.WriteFile(filepath.Join(h.deployState, "validate-next"), []byte(h.repo.base+"\n"), 0o644)
		},
		// A validation that runs, or one stopped before its end, has no final result yet.
		"validation result": func(h *devLoopHost) { h.validateStatus("pending") },
		"validation start": func(h *devLoopHost) {
			_ = os.WriteFile(filepath.Join(h.stubPath, "validate-status.json"), []byte(`{"total_count":1,"statuses":[{"context":"staging/deploy","state":"success"}]}`), 0o644)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newDevLoopHost(t)
			due(h)
			round, out := h.round("tenant-operator", 2)
			if code := exitCode(t, round, 15*time.Second); code != 75 || strings.Contains(out.String(), "locks held") || !strings.Contains(out.String(), "develop") {
				t.Errorf("a round with develop's %s due exited %d:\n%s\nwant 75 naming develop, before any lock", name, code, out)
			}
		})
	}
}

// A head whose artifacts run failed is not deployed until it is run again, so it holds no round.
// A failed validation is a final result: the deployer hands it no second run, so it holds
// no round.
func TestADevRoundRunsBesideADevelopHeadWhoseValidationFailed(t *testing.T) {
	h := newDevLoopHost(t)
	h.validateStatus("failure")
	_, out := h.round("tenant-operator", 30)
	if !waitFor(t, out, "locks held", 10*time.Second) {
		t.Errorf("a round waited for a develop head whose validation failed:\n%s", out)
	}
}

func TestADevRoundRunsBesideADevelopHeadWhoseBuildFailed(t *testing.T) {
	h := newDevLoopHost(t)
	head := h.repo.advanceDevelop(t)
	if err := os.WriteFile(filepath.Join(h.deployState, "failed-build"), []byte(head+" 123/1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, out := h.round("tenant-operator", 30)
	if !waitFor(t, out, "locks held", 10*time.Second) {
		t.Errorf("a round waited for a develop head whose build failed:\n%s", out)
	}
}

// A commit that does not hold the develop commit staging runs would run a platform older than
// staging's, and its journey fails on fixes it lacks: the round refuses it before any lock.
func TestADevRoundRefusesACommitBehindTheOneStagingRuns(t *testing.T) {
	h := newDevLoopHost(t)
	h.handle(h.repo.advanceDevelop(t))
	round, out := h.round("tenant-operator", 2)
	if code := exitCode(t, round, 15*time.Second); code != 2 || strings.Contains(out.String(), "locks held") || !strings.Contains(out.String(), "rebase") {
		t.Errorf("a round of a commit behind staging's exited %d:\n%s\nwant 2, asking for a rebase, before any lock", code, out)
	}
}
