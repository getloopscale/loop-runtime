// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package github

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type fakeProjectRepoLookup struct{}

func (fakeProjectRepoLookup) GetByProject(context.Context, string, string) (string, int64, error) {
	return "owner/repo", 7, nil
}

type fakeServedAppsLookup struct{ apps []string }

func (fakeServedAppsLookup) GetCommitSHA(context.Context, string) (string, error) {
	return "abc123", nil
}
func (f fakeServedAppsLookup) GetServedAppNames(context.Context, string) ([]string, error) {
	return f.apps, nil
}

// statusCapture serves the GitHub API and records the last commit status posted.
func statusCapture(t *testing.T) (*AppClient, *map[string]string) {
	t.Helper()
	got := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/statuses/") {
			body, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(body, &got); err != nil {
				t.Errorf("status body is not JSON: %s", body)
			}
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "ghs_x", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)})
	}))
	t.Cleanup(srv.Close)
	c := newTestAppClient(t, srv)
	c.httpClient = redirectingClient(srv.URL)
	return c, &got
}

func TestOnBuildSucceededLinksToTheDeployedAppsRealURL(t *testing.T) {
	// Arrange: the project's one served app is called "checkout", not "api".
	client, got := statusCapture(t)
	n := NewStatusNotifier(client, fakeProjectRepoLookup{}, fakeServedAppsLookup{apps: []string{"checkout"}}, "getloopscale.app", slog.Default())

	// Act
	n.OnBuildSucceeded(context.Background(), "tn-1", "shop", "build-1", "production")

	// Assert
	if want := "https://tn-1-shop-checkout-production.getloopscale.app"; (*got)["target_url"] != want {
		t.Errorf("target_url = %q, want %q", (*got)["target_url"], want)
	}
}

func TestOnBuildSucceededDoesNotGuessAURLForSeveralApps(t *testing.T) {
	client, got := statusCapture(t)
	n := NewStatusNotifier(client, fakeProjectRepoLookup{}, fakeServedAppsLookup{apps: []string{"web", "admin"}}, "getloopscale.app", slog.Default())

	n.OnBuildSucceeded(context.Background(), "tn-1", "shop", "build-1", "production")

	if (*got)["state"] != "success" {
		t.Fatalf("state = %q, want success", (*got)["state"])
	}
	if (*got)["target_url"] != "" {
		t.Errorf("target_url = %q, want none — there is no single URL for several apps", (*got)["target_url"])
	}
}

func TestOnDeployFailedMarksTheCommitOfTheBuildAsFailure(t *testing.T) {
	client, got := statusCapture(t)
	n := NewStatusNotifier(client, fakeProjectRepoLookup{}, fakeServedAppsLookup{}, "getloopscale.app", slog.Default())

	n.OnDeployFailed(context.Background(), "tn-1", "shop", "build-1", "Sync timeout: service did not become healthy within the time limit", false)

	if (*got)["state"] != "failure" {
		t.Errorf("state = %q, want failure", (*got)["state"])
	}
	if !strings.Contains((*got)["description"], "Sync timeout") {
		t.Errorf("description = %q, want the reason the deploy failed", (*got)["description"])
	}
}

// GitHub refuses a description over 140 characters, and the status would stay pending.
func TestOnDeployFailedKeepsTheDescriptionWithinGitHubsLimit(t *testing.T) {
	client, got := statusCapture(t)
	n := NewStatusNotifier(client, fakeProjectRepoLookup{}, fakeServedAppsLookup{}, "getloopscale.app", slog.Default())

	n.OnDeployFailed(context.Background(), "tn-1", "shop", "build-1", strings.Repeat("x", 300), false)

	if len((*got)["description"]) > 140 {
		t.Errorf("description has %d characters, GitHub accepts 140", len((*got)["description"]))
	}
}

// A deploy a newer one replaced did not fail on its own code: error, not failure.
func TestOnDeployFailedMarksASupersededDeployAsError(t *testing.T) {
	client, got := statusCapture(t)
	n := NewStatusNotifier(client, fakeProjectRepoLookup{}, fakeServedAppsLookup{}, "getloopscale.app", slog.Default())

	n.OnDeployFailed(context.Background(), "tn-1", "shop", "build-1", "Superseded by a newer deploy of this environment (build-2)", true)

	if (*got)["state"] != "error" {
		t.Errorf("state = %q, want error", (*got)["state"])
	}
	if !strings.Contains((*got)["description"], "Superseded") {
		t.Errorf("description = %q, want it to say the deploy was superseded", (*got)["description"])
	}
}

// The context is what the customer reads on their commit and what a branch protection of theirs
// names. It carries the product name, not the name of the component that posts it.
func TestCommitStatusesCarryTheProductContext(t *testing.T) {
	client, got := statusCapture(t)
	n := NewStatusNotifier(client, fakeProjectRepoLookup{}, fakeServedAppsLookup{apps: []string{"checkout"}}, "getloopscale.app", slog.Default())

	n.OnBuildSucceeded(context.Background(), "tn-1", "shop", "build-1", "production")

	if (*got)["context"] != "loopscale/deploy" {
		t.Errorf("context = %q, want loopscale/deploy", (*got)["context"])
	}
	if DeployStatusContext != "loopscale/deploy" {
		t.Errorf("DeployStatusContext = %q, want loopscale/deploy", DeployStatusContext)
	}
}

// A delivery activation's callback runs at least once (#1664): a second delivery of the same
// activation posts the same status to the same commit and context. GitHub keeps the latest
// status per context, so the commit shows one success either way.
func TestOnBuildSucceededDeliveredTwicePostsTheSameStatus(t *testing.T) {
	var posts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/statuses/") {
			body, _ := io.ReadAll(r.Body)
			posts = append(posts, r.URL.Path+" "+string(body))
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "ghs_x", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)})
	}))
	t.Cleanup(srv.Close)
	client := newTestAppClient(t, srv)
	client.httpClient = redirectingClient(srv.URL)
	n := NewStatusNotifier(client, fakeProjectRepoLookup{}, fakeServedAppsLookup{apps: []string{"checkout"}}, "getloopscale.app", slog.Default())

	n.OnBuildSucceeded(context.Background(), "tn-1", "shop", "build-1", "production")
	n.OnBuildSucceeded(context.Background(), "tn-1", "shop", "build-1", "production")

	if len(posts) != 2 || posts[0] != posts[1] {
		t.Fatalf("statuses posted = %q, want the same one twice", posts)
	}
	if !strings.Contains(posts[0], "/statuses/abc123 ") || !strings.Contains(posts[0], `"context":"`+DeployStatusContext+`"`) {
		t.Fatalf("status = %s, want the build's commit and the deploy context", posts[0])
	}
}
