// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The staging host reads loop-runtime over HTTPS. A private repository answers 401 to a git
// that has no credential, so the deploy and the rebuild hand git the staging App's token.

// privateGit serves the repository at dir over git's HTTP protocol to who carries the App's
// token, and returns its URL.
func privateGit(t *testing.T, dir string) string {
	t.Helper()
	execPath, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatal(err)
	}
	backend := &cgi.Handler{
		Path: filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend"),
		Env:  []string{"GIT_PROJECT_ROOT=" + filepath.Dir(dir), "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=safe.directory", "GIT_CONFIG_VALUE_0=*"},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, password, _ := r.BasicAuth(); password != appToken(1) {
			w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
			http.Error(w, "Repository not found.", http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return server.URL + "/" + filepath.Base(dir) + "/.git"
}

func TestStagingDeployReadsAPrivateRepositoryWithTheAppsToken(t *testing.T) {
	h := newDeployHarness(t)
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	h.github.app = newFakeGitHubApp(t)
	h.extraEnv = append(h.github.app.appFiles(t, h.server.URL), "DEPLOY_REMOTE="+privateGit(t, h.remote))

	out, err := h.deploy()

	if err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}
	if got := strings.Join(h.github.contexts(), ","); got != "staging/deploy=pending,staging/deploy=success" {
		t.Errorf("statuses %s, want a deploy", got)
	}
	if strings.Contains(out, appToken(1)) {
		t.Errorf("the token reached the log:\n%s", out)
	}
}

func TestStagingRebuildReadsAPrivateRepositoryWithTheAppsToken(t *testing.T) {
	h := newDeployHarness(t)
	app := newFakeGitHubApp(t)
	github := httptest.NewServer(app)
	t.Cleanup(github.Close)
	state := t.TempDir()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/rebuild.sh"))
	cmd.Env = append(append(os.Environ(), app.appFiles(t, github.URL)...),
		"DEPLOY_REMOTE="+privateGit(t, h.remote), "DEPLOY_STATE_DIR="+state,
		"REBUILD_UP_CMD="+stub(t, "exit 0"), "REBUILD_ALARM_CMD="+stub(t, "exit 0"),
		"REBUILD_RESTORE_DRILL_CMD="+stub(t, "exit 0"))

	out, err := cmd.CombinedOutput()

	if err != nil {
		t.Fatalf("rebuild failed: %v\n%s", err, out)
	}
	config, err := os.ReadFile(filepath.Join(state, "checkout/.git/config"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out)+string(config), appToken(1)) {
		t.Error("the token reached the log or the checkout's git config")
	}
}
