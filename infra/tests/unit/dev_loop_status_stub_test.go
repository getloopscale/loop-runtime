// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// A dev round sends validate's GitHub calls to a stub on 127.0.0.1, so it writes nothing to
// GitHub. validate's prepare also reads GitHub there: alarm.sh check-openai-key lists the open
// alarm issues before it clears one (getloopscale/loop-runtime#2029). A stub that answered every
// read 404 stopped each round before its journey. The stub answers a read with GitHub's own
// answer and keeps every write to itself.

// alarmGitHub is GitHub for the round: it answers the open alarm issues and records every request.
type alarmGitHub struct {
	mu       sync.Mutex
	requests []string
}

func (g *alarmGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	g.requests = append(g.requests, fmt.Sprintf("%s %s auth=%t", r.Method, r.URL.RequestURI(), r.Header.Get("Authorization") == "Bearer status-token"))
	g.mu.Unlock()
	if r.Method == http.MethodGet && r.URL.Path == "/repos/getloopscale/loop-runtime/issues" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"number":7,"title":"staging alarm: openai-key","state":"open"}]`))
		return
	}
	http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
}

func (g *alarmGitHub) seen() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.requests...)
}

// alarmClearRepo is a repository whose commit under test holds an infra/validate/validate.sh
// that clears the openai-key alarm with the repository's own alarm.sh, as prepare does once
// OpenAI takes the key, and records its exit and output in record.
func alarmClearRepo(t *testing.T, record, tokenFile string) devLoopRepo {
	t.Helper()
	r := devLoopRepo{dir: t.TempDir()}
	devLoopGit(t, r.dir, "init", "-q", "-b", "develop")
	devLoopGit(t, r.dir, "commit", "-q", "--allow-empty", "-m", "deployed")
	r.base = devLoopGit(t, r.dir, "rev-parse", "HEAD")
	devLoopGit(t, r.dir, "switch", "-q", "-c", "dev/test")
	validate := filepath.Join(r.dir, "infra", "validate", "validate.sh")
	if err := os.MkdirAll(filepath.Dir(validate), 0o755); err != nil {
		t.Fatal(err)
	}
	// The round's PATH starts with the test's directory of stand-ins, whose curl also answers the
	// round's own wait for its stub at once. validate.sh drops that directory, waits for the stub
	// with the real curl, and runs alarm.sh with the real curl and jq.
	body := fmt.Sprintf("PATH=${PATH#*:}\n"+
		"for i in $(seq 50); do curl -fsS -o /dev/null -X POST \"$DEPLOY_GITHUB_API/ready\" && break; sleep 0.2; done\n"+
		"out=$(GITHUB_APP_CONFIG= DEPLOY_STATUS_TOKEN_FILE=%q ALARM_NTFY_TOPIC_FILE=/nonexistent "+
		"bash %q clear openai-key 'OpenAI takes the key again.' 2>&1); "+
		"echo \"exit=$? $out\" >>%q\n", tokenFile, filepath.Join(repoRoot(), "infra", "staging", "alarm.sh"), record)
	if err := os.WriteFile(validate, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	devLoopGit(t, r.dir, "add", "infra/validate/validate.sh")
	devLoopGit(t, r.dir, "commit", "-q", "-m", "journey under test")
	r.sha = devLoopGit(t, r.dir, "rev-parse", "HEAD")
	devLoopGit(t, r.dir, "switch", "-q", "develop")
	return r
}

func TestADevRoundAnswersValidatesGitHubReadsAndKeepsItsWrites(t *testing.T) {
	github := &alarmGitHub{}
	server := httptest.NewServer(github)
	defer server.Close()

	stubs, state := t.TempDir(), t.TempDir()
	record := filepath.Join(t.TempDir(), "record")
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("status-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := alarmClearRepo(t, record, tokenFile)
	if err := os.WriteFile(filepath.Join(state, "handled"), []byte(repo.base+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	githubEnv := writeDevLoopGitHubStubs(t, stubs)
	for name, body := range map[string]string{
		"kubectl": "#!/bin/sh\n",
		"helm":    "#!/bin/sh\nexit 1\n",
	} {
		if err := os.WriteFile(filepath.Join(stubs, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "staging", "dev-loop.sh"), repo.sha, "app-lifecycle")
	cmd.Env = append(os.Environ(),
		"PATH="+stubs+":"+os.Getenv("PATH"),
		"DEV_LOOP_LOCK_DIR="+t.TempDir(),
		"DEV_LOOP_LEFT_DIR="+t.TempDir(),
		"DEV_LOOP_KENV=/nonexistent",
		"DEV_LOOP_STUB_PORT=18996",
		"DEV_LOOP_GITHUB_API="+server.URL,
		"DEV_LOOP_JOURNEY_SECONDS=120",
		"DEV_LOOP_REBUILD_WINDOW_UTC="+time.Now().UTC().Add(12*time.Hour).Format("15:04"),
		githubEnv,
	)
	cmd.Env = append(cmd.Env, repo.env(state)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the round failed: %v\n%s", err, out)
	}
	ran, _ := os.ReadFile(record)
	if !strings.Contains(string(ran), "exit=0 ") || !strings.Contains(string(ran), "alarm openai-key: cleared #7") {
		t.Errorf("alarm.sh did not clear the open alarm through the round's stub:\n%s\nround output:\n%s", ran, out)
	}
	seen := github.seen()
	want := "GET /repos/getloopscale/loop-runtime/issues?state=open&labels=staging-alarm&per_page=100 auth=true"
	read := false
	for _, r := range seen {
		if r == want {
			read = true
		}
		if !strings.HasPrefix(r, "GET ") {
			t.Errorf("the round wrote to GitHub: %s", r)
		}
	}
	if !read {
		t.Errorf("GitHub never answered the alarm's read with its token; it saw %q", seen)
	}
}
