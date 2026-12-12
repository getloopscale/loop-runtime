// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The deploy, the validation, the restore drill and the alarms call GitHub with the staging
// App's installation token once the host has the App (infra/staging/github-token.sh), and
// mint it once for all their calls.

// everyCallCarries fails the test unless every recorded call sent want.
func everyCallCarries(t *testing.T, auths []string, want string) {
	t.Helper()
	if len(auths) == 0 {
		t.Fatal("no call reached the GitHub API")
	}
	for i, got := range auths {
		if got != want {
			t.Errorf("call %d sent Authorization %q, want %q", i+1, got, want)
		}
	}
}

func TestStagingDeployCallsGitHubWithTheAppsToken(t *testing.T) {
	h := newDeployHarness(t)
	h.commit(stagingPins + "# change\n")
	h.artifactsRun("completed", "success")
	h.github.app = newFakeGitHubApp(t)
	h.extraEnv = h.github.app.appFiles(t, h.server.URL)

	if out, err := h.deploy(); err != nil {
		t.Fatalf("deploy failed: %v\n%s", err, out)
	}

	everyCallCarries(t, h.github.auths, "Bearer "+appToken(1))
	if n := h.github.app.mintCount(); n != 1 {
		t.Errorf("the deploy minted %d tokens, want 1 reused for every call", n)
	}
}

func TestStagingValidateReportsWithTheAppsToken(t *testing.T) {
	h := newValidateHarness(t)
	h.github.app = newFakeGitHubApp(t)
	h.extraEnv = h.github.app.appFiles(t, h.server.URL)

	if out, err := h.validate(validatedSHA); err != nil {
		t.Fatalf("validate failed: %v\n%s", err, out)
	}

	everyCallCarries(t, h.github.auths, "Bearer "+appToken(1))
}

func TestTheRestoreDrillReportsWithTheAppsToken(t *testing.T) {
	github := &fakeStatuses{issues: &fakeIssues{app: newFakeGitHubApp(t)}}

	if _, err := restoreDrillWith(t, github, "exit 0"); err != nil {
		t.Fatalf("restore drill failed: %v", err)
	}

	everyCallCarries(t, github.issues.auths, "Bearer "+appToken(1))
}

func TestAnAlarmIsRaisedWithTheAppsToken(t *testing.T) {
	issues := &fakeIssues{app: newFakeGitHubApp(t)}
	server := httptest.NewServer(issues)
	defer server.Close()

	runAlarm(t, append(alarmEnv(t, server), issues.app.appFiles(t, server.URL)...), "raise", "disk", "full")

	if len(issues.issues) != 1 {
		t.Fatalf("raise opened %+v", issues.issues)
	}
	everyCallCarries(t, issues.auths, "Bearer "+appToken(1))
}

// appTokenCheckEnv points the token check at a status token, a GHCR pull token and the
// App; statusToken empty leaves the status token file missing.
func appTokenCheckEnv(t *testing.T, issues *fakeIssues, server *httptest.Server, statusToken string) []string {
	t.Helper()
	dir := t.TempDir()
	status := filepath.Join(dir, "github-status-token")
	if statusToken != "" {
		if err := os.WriteFile(status, []byte(statusToken), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pull := filepath.Join(dir, "ghcr-pull.json")
	if err := os.WriteFile(pull, []byte(`{"username": "someone", "password": "pull-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "DEPLOY_GITHUB_API="+server.URL, "DEPLOY_STATUS_TOKEN_FILE="+status,
		"ALARM_TOKEN_FILES="+status+" "+pull)
	return append(env, issues.app.appFiles(t, server.URL)...)
}

// Once the App writes the statuses, the old status token is only a fallback, and the host
// may drop it: the check does not report it missing.
func TestTheTokenCheckAcceptsAMissingStatusTokenWithAnApp(t *testing.T) {
	issues := &fakeIssues{app: newFakeGitHubApp(t), expiries: map[string]string{"pull-secret": expiryIn(60)}}
	server := httptest.NewServer(issues)
	defer server.Close()

	runAlarm(t, appTokenCheckEnv(t, issues, server, ""), "check-tokens")

	if len(issues.issues) != 0 {
		t.Fatalf("a healthy App and a missing status token raised %+v", issues.issues)
	}
}

func TestTheTokenCheckRaisesTheAlarmWhenGitHubRefusesTheApp(t *testing.T) {
	issues := &fakeIssues{app: newFakeGitHubApp(t), expiries: map[string]string{"status-secret": expiryIn(60), "pull-secret": expiryIn(60)}}
	server := httptest.NewServer(issues)
	defer server.Close()
	env := appTokenCheckEnv(t, issues, server, "status-secret")

	runAlarm(t, env, "check-tokens")
	if len(issues.issues) != 0 {
		t.Fatalf("a healthy App raised %+v", issues.issues)
	}

	// A token the check minted a moment ago must not hide that GitHub now refuses the App.
	issues.app.refuse = true
	runAlarm(t, env, "check-tokens")

	if len(issues.issues) != 1 || !strings.Contains(issues.issues[0].Comments[0], "staging GitHub App") {
		t.Fatalf("an App GitHub refuses raised %+v", issues.issues)
	}
	if strings.Contains(issues.issues[0].Comments[0], "ghs_") {
		t.Errorf("the alarm leaks a token: %q", issues.issues[0].Comments[0])
	}
}
