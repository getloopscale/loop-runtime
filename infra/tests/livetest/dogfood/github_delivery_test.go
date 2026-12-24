// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The signature is the one GitHub documents for its example: secret "It's a Secret to
// Everybody" and payload "Hello, World!".
func TestSignGitHubDeliveryMatchesGitHubsExample(t *testing.T) {
	got := SignGitHubDelivery("It's a Secret to Everybody", []byte("Hello, World!"))
	want := "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"
	if got != want {
		t.Fatalf("SignGitHubDelivery = %s, want %s", got, want)
	}
}

func TestDeliverGitHubEventSendsWhatGitHubSends(t *testing.T) {
	var got *http.Request
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		body, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"ok":true,"duplicate":true}`))
	}))
	t.Cleanup(srv.Close)
	push, err := GitHubPush{Repo: "acme/app", Branch: "main", Before: "a", After: "b", InstallationID: 7}.Body()
	if err != nil {
		t.Fatal(err)
	}

	answer, err := DeliverGitHubEvent(context.Background(), srv.Client(), srv.URL+"/", "push", "guid-1", push, "s3")

	if err != nil || answer.Status != http.StatusOK || !strings.Contains(answer.Body, "duplicate") {
		t.Fatalf("answer = %+v, %v", answer, err)
	}
	if got.URL.Path != "/api/v1/webhooks/github" || got.Header.Get("X-GitHub-Event") != "push" || got.Header.Get("X-GitHub-Delivery") != "guid-1" {
		t.Errorf("request = %s %v", got.URL.Path, got.Header)
	}
	if got.Header.Get("X-Hub-Signature-256") != SignGitHubDelivery("s3", body) {
		t.Error("the body is not the one signed")
	}
	var event struct {
		Ref, After string
		Repository struct {
			FullName      string `json:"full_name"`
			DefaultBranch string `json:"default_branch"`
		}
		Installation struct{ ID int64 }
	}
	if err := json.Unmarshal(body, &event); err != nil {
		t.Fatal(err)
	}
	if event.Ref != "refs/heads/main" || event.After != "b" || event.Repository.FullName != "acme/app" || event.Repository.DefaultBranch != "main" || event.Installation.ID != 7 {
		t.Errorf("event = %+v", event)
	}
}

func TestLoadGitHubWebhookSecretReadsTheAppFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "github-app.json")
	if err := os.WriteFile(path, []byte(`{"app-id":"1","webhook-secret":"whs"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(GitHubAppFileEnv, path)
	if got, err := LoadGitHubWebhookSecret(); err != nil || got != "whs" {
		t.Fatalf("LoadGitHubWebhookSecret = %q, %v", got, err)
	}
	if err := os.WriteFile(path, []byte(`{"app-id":"1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadGitHubWebhookSecret(); err == nil {
		t.Error("an App file with no webhook secret was read")
	}
	t.Setenv(GitHubAppFileEnv, "")
	if _, err := LoadGitHubWebhookSecret(); err == nil {
		t.Error("no App file named, and no error")
	}
}

func TestLinesHoldingKeepsTheLinesWithEverySubstring(t *testing.T) {
	text := "[pod/a] {\"msg\":\"moved\",\"sha\":\"x\"}\n[pod/a] {\"msg\":\"moved\",\"sha\":\"y\"}\n\n[pod/b] {\"msg\":\"other\",\"sha\":\"x\"}\n"
	got := LinesHolding(text, "moved", `"sha":"x"`)
	if len(got) != 1 || !strings.Contains(got[0], `"sha":"x"`) {
		t.Fatalf("LinesHolding = %q", got)
	}
}
