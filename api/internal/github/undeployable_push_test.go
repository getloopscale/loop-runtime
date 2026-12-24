// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package github

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// pushTo runs HandlePush against a repository with the given files and
// returns the commit statuses GitHub received.
func pushTo(t *testing.T, files map[string]string) []CommitStatus {
	t.Helper()
	deployer, submitter, statuses := statusRecordingDeployer(t, files)
	err := deployer.HandlePush(context.Background(), PushRequest{
		RepoFullName: "owner/repo", Branch: "main", CommitSHA: "sha123", InstallationID: 1,
		TenantID: "tenant-1", ProjectName: "project-1", CommitMessage: "msg", SenderLogin: "user",
	})
	if err != nil {
		t.Fatalf("HandlePush: %v", err)
	}
	if submitter.submittedReq != nil {
		t.Fatal("a build was submitted for a repository that cannot be deployed")
	}
	return statuses()
}

// statusRecordingDeployer is an AutoDeployer whose GitHub serves a repository
// with the given files and records the commit statuses it receives.
func statusRecordingDeployer(t *testing.T, files map[string]string) (*AutoDeployer, *fakeBuildSubmitter, func() []CommitStatus) {
	t.Helper()
	tarball := makeTarGz(t, files).Bytes()
	var mu sync.Mutex
	var statuses []CommitStatus
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/tarball/"):
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(tarball)
		case strings.Contains(r.URL.Path, "/statuses/"):
			body, _ := io.ReadAll(r.Body)
			var sent struct {
				State       string `json:"state"`
				Description string `json:"description"`
				Context     string `json:"context"`
			}
			_ = json.Unmarshal(body, &sent)
			mu.Lock()
			statuses = append(statuses, CommitStatus{State: sent.State, Description: sent.Description, Context: sent.Context})
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"token":      "ghs_test_token",
				"expires_at": time.Now().Add(time.Hour).Format(time.RFC3339),
			})
		}
	}))
	t.Cleanup(server.Close)
	appClient := newTestAppClient(t, server)
	appClient.httpClient = redirectingClient(server.URL)
	submitter := &fakeBuildSubmitter{}
	deployer := NewAutoDeployer(AutoDeployConfig{AppClient: appClient, BuildSubmitter: submitter, Logger: slog.Default(),
		ObjectStore: &fakeObjectUploader{}, SourceArchives: newMemorySources()})
	return deployer, submitter, func() []CommitStatus {
		mu.Lock()
		defer mu.Unlock()
		return append([]CommitStatus(nil), statuses...)
	}
}

// A pull request whose descriptor the push would refuse builds no preview from
// the apps of the last build: the commit fails with the same refusal (#1375).
func TestPrepareSourceBundleRefusesAnInvalidDescriptorOnTheCommit(t *testing.T) {
	deployer, _, statuses := statusRecordingDeployer(t, map[string]string{
		"owner-repo-abc123/loopscale.yaml": "apps:\n  web:\n    runtime: node\n    start: node server.js\n    port: \"8080\"\n",
	})

	prepared, err := deployer.PrepareSourceBundle(context.Background(), "owner/repo", "sha123", 1, "tenant-1")

	var invalid *InvalidDeployDescriptorError
	if !errors.As(err, &invalid) || prepared.Descriptor != nil {
		t.Fatalf("PrepareSourceBundle = (%+v, %v), want the descriptor refused", prepared.Descriptor, err)
	}
	got := statuses()
	if len(got) != 1 || got[0].State != "failure" || got[0].Context != "loopscale/deploy" {
		t.Fatalf("commit statuses = %+v, want one failure on loopscale/deploy", got)
	}
	if want := `loopscale.yaml is invalid: apps.web.port: expected integer, got string "8080"`; got[0].Description != want {
		t.Errorf("description = %q, want %q", got[0].Description, want)
	}
}

func TestHandlePush_AnInvalidDescriptorMarksTheCommitFailedWithTheReason(t *testing.T) {
	statuses := pushTo(t, map[string]string{
		"owner-repo-abc123/main.go":       "package main",
		"owner-repo-abc123/loopzero.yaml": "project: hello\napps:\n  web:\n    runtime: node\n",
	})

	if len(statuses) != 1 {
		t.Fatalf("commit statuses = %+v, want exactly one", statuses)
	}
	got := statuses[0]
	if got.State != "failure" || got.Context != "loopscale/deploy" {
		t.Errorf("status = %+v, want failure on loopscale/deploy", got)
	}
	if !strings.HasPrefix(got.Description, "loopzero.yaml is invalid: apps.web.start: missing required field") {
		t.Errorf("description = %q, want the descriptor's own reason", got.Description)
	}
	if len(got.Description) > commitStatusDescriptionLimit {
		t.Errorf("description has %d characters, GitHub accepts %d", len(got.Description), commitStatusDescriptionLimit)
	}
}

func TestHandlePush_AMissingDescriptorMarksTheCommitFailed(t *testing.T) {
	statuses := pushTo(t, map[string]string{"owner-repo-abc123/main.go": "package main"})

	if len(statuses) != 1 || statuses[0].State != "failure" {
		t.Fatalf("commit statuses = %+v, want one failure", statuses)
	}
	if !strings.Contains(statuses[0].Description, "loopscale.yaml") {
		t.Errorf("description = %q, want it to name loopscale.yaml", statuses[0].Description)
	}
}

// A commit status holds 140 characters. A descriptor with several problems names
// the first and how many more there are, so the status never ends inside a
// problem or inside a character.
func TestHandlePush_ADescriptorWithSeveralProblemsSaysHowManyMoreThereAre(t *testing.T) {
	statuses := pushTo(t, map[string]string{
		"owner-repo-abc123/main.go":        "package main",
		"owner-repo-abc123/loopscale.yaml": "project: Héllo\napps:\n  web:\n    port: \"8080\"\n    replica: 3\n",
	})

	if len(statuses) != 1 {
		t.Fatalf("commit statuses = %+v, want exactly one", statuses)
	}
	want := `loopscale.yaml is invalid: apps.web.port: expected integer, got string "8080" (and 4 more; run loopscale validate)`
	if got := statuses[0].Description; got != want {
		t.Errorf("description = %q, want %q", got, want)
	}
}

func TestFitCommitStatusDescriptionCutsWholeCharacters(t *testing.T) {
	got := fitCommitStatusDescription(strings.Repeat("é", commitStatusDescriptionLimit))
	if !utf8.ValidString(got) || utf8.RuneCountInString(got) > commitStatusDescriptionLimit {
		t.Fatalf("fit = %q (%d characters), want valid UTF-8 within %d", got, utf8.RuneCountInString(got), commitStatusDescriptionLimit)
	}
}
