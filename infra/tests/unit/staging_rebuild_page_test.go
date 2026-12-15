// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// Alertmanager holds staging's alerts back while the nightly rebuild runs, so a rebuild that
// fails or never ends has to reach the phone by itself (#552). alarm.sh pushes to ntfy
// directly; before, it only opened an issue, and a killed rebuild did not do even that.

const ntfyTopic = "a-secret-topic"

type fakeNtfy struct {
	mu     sync.Mutex
	pushes []string
	status int
}

func (f *fakeNtfy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pushes = append(f.pushes, r.URL.Path+" "+r.Header.Get("Priority")+" "+r.Header.Get("Title")+" "+string(body))
	if f.status != 0 {
		w.WriteHeader(f.status)
	}
}

// pagedEnv is alarmEnv with a topic and an ntfy the test serves.
func pagedEnv(t *testing.T, issues *fakeIssues, ntfy *fakeNtfy) []string {
	t.Helper()
	github, push := httptest.NewServer(issues), httptest.NewServer(ntfy)
	t.Cleanup(github.Close)
	t.Cleanup(push.Close)
	topic := filepath.Join(t.TempDir(), "topic")
	if err := os.WriteFile(topic, []byte(ntfyTopic+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return append(alarmEnv(t, github), "ALARM_NTFY_URL="+push.URL, "ALARM_NTFY_TOPIC_FILE="+topic)
}

// runRebuild runs rebuild.sh with args; up is the script that stands in for the rebuild.
func runRebuild(t *testing.T, env []string, state, up string, args ...string) (string, error) {
	t.Helper()
	h := newDeployHarness(t)
	cmd := exec.Command("bash", append([]string{filepath.Join(repoRoot(), "infra/staging/rebuild.sh")}, args...)...)
	cmd.Env = append(env, "DEPLOY_REMOTE="+h.remote, "DEPLOY_STATE_DIR="+state,
		"REBUILD_UP_CMD="+stub(t, up),
		"REBUILD_ALARM_CMD=bash "+filepath.Join(repoRoot(), "infra/staging/alarm.sh"),
		"REBUILD_RESTORE_DRILL_CMD="+stub(t, "exit 0"))
	out, err := cmd.CombinedOutput()
	t.Logf("rebuild.sh %v:\n%s", args, out)
	return string(out), err
}

func TestAFailedRebuildPagesOnce(t *testing.T) {
	issues, ntfy, state := &fakeIssues{}, &fakeNtfy{}, t.TempDir()
	env := pagedEnv(t, issues, ntfy)

	out, err := runRebuild(t, env, state, "exit 4")
	if err == nil {
		t.Fatal("a failed rebuild exited 0")
	}
	// systemd runs this next (ExecStopPost), and the failure is already reported.
	if _, err := runRebuild(t, append(env, "SERVICE_RESULT=exit-code"), state, "exit 0", "stopped"); err != nil {
		t.Fatal(err)
	}

	if len(ntfy.pushes) != 1 || !strings.HasPrefix(ntfy.pushes[0], "/"+ntfyTopic+" high staging alarm: rebuild") {
		t.Errorf("pushes = %q, want one high priority push about the rebuild", ntfy.pushes)
	}
	if len(issues.issues) != 1 || len(issues.issues[0].Comments) != 1 {
		t.Errorf("issues = %+v, want one issue with one report", issues.issues)
	}
	if strings.Contains(out, ntfyTopic) {
		t.Error("the output prints the topic, which is a secret")
	}
}

// A rebuild systemd kills or never starts runs no code of its own to raise the alarm.
func TestARebuildStoppedBySystemdPages(t *testing.T) {
	for _, result := range []string{"timeout", "signal", "oom-kill", "exit-code"} {
		issues, ntfy := &fakeIssues{}, &fakeNtfy{}
		if _, err := runRebuild(t, append(pagedEnv(t, issues, ntfy), "SERVICE_RESULT="+result), t.TempDir(), "exit 0", "stopped"); err != nil {
			t.Fatal(err)
		}
		if len(ntfy.pushes) != 1 || !strings.Contains(ntfy.pushes[0], result) || len(issues.issues) != 1 {
			t.Errorf("%s: pushes = %q, %d issues; want one of each, naming the result", result, ntfy.pushes, len(issues.issues))
		}
	}
}

func TestARebuildThatTakesTooLongPagesWhileItRuns(t *testing.T) {
	issues, ntfy := &fakeIssues{}, &fakeNtfy{}
	if _, err := runRebuild(t, append(pagedEnv(t, issues, ntfy), "REBUILD_LATE_AFTER=1"), t.TempDir(), "sleep 6"); err != nil {
		t.Fatal(err)
	}
	if len(ntfy.pushes) == 0 || !strings.Contains(ntfy.pushes[0], "still running") {
		t.Errorf("pushes = %q, want the first to say the rebuild is still running", ntfy.pushes)
	}
}

func TestAGoodRebuildPagesNobody(t *testing.T) {
	issues, ntfy, state := &fakeIssues{}, &fakeNtfy{}, t.TempDir()
	env := pagedEnv(t, issues, ntfy)
	if _, err := runRebuild(t, env, state, "exit 0"); err != nil {
		t.Fatal(err)
	}
	if _, err := runRebuild(t, append(env, "SERVICE_RESULT=success"), state, "exit 0", "stopped"); err != nil {
		t.Fatal(err)
	}
	if len(ntfy.pushes) != 0 || len(issues.issues) != 0 {
		t.Errorf("pushes = %q, issues = %+v", ntfy.pushes, issues.issues)
	}
}

func TestTheIssueIsOpenedWhenThePushFails(t *testing.T) {
	issues, ntfy := &fakeIssues{}, &fakeNtfy{status: http.StatusInternalServerError}
	runAlarm(t, pagedEnv(t, issues, ntfy), "raise", "rebuild", "failed")
	if len(issues.issues) != 1 {
		t.Errorf("%d issues, want 1", len(issues.issues))
	}
}

// The disk check runs every hour and would push every hour.
func TestOtherAlarmsDoNotPage(t *testing.T) {
	issues, ntfy := &fakeIssues{}, &fakeNtfy{}
	runAlarm(t, append(pagedEnv(t, issues, ntfy), "ALARM_DISK_LIMIT_PERCENT=0"), "check-disk")
	if len(ntfy.pushes) != 0 {
		t.Errorf("pushes = %q", ntfy.pushes)
	}
}

func TestTheRebuildUnitReportsHoweverItStops(t *testing.T) {
	unit := readRepoFile(t, "infra", "staging", "systemd", "loop-runtime-staging-rebuild.service")
	if !regexp.MustCompile(`(?m)^ExecStopPost=/usr/local/lib/loop-runtime-staging/rebuild\.sh stopped$`).MatchString(unit) {
		t.Error("the unit does not run rebuild.sh stopped after the rebuild")
	}
}
