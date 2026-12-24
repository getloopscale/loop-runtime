// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package github

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/github/webhook"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

func deployableFiles() map[string]string {
	return map[string]string{"owner-repo-abc123/loopscale.yaml": minimalLoopRuntimeYaml, "owner-repo-abc123/server.js": "x"}
}

func stagingConfig() AutoDeployConfig {
	return AutoDeployConfig{ObjectStore: &fakeObjectUploader{}, SourceArchives: newMemorySources()}
}

// A build the platform refuses for what the commit asks was retried by the
// webhook inbox five times, one failed build each, and the commit never said why
// (#879). It now fails the commit with the reason, and the delivery is done.
func TestHandlePush_ARefusedBuildMarksTheCommitFailedWithTheReason(t *testing.T) {
	cfg := stagingConfig()
	cfg.BuildSubmitter = &fakeBuildSubmitter{err: &BuildRefusedError{Reason: `normalize app "web": unsupported app type "cron"`, Err: errors.New("x")}}

	run := runPush(t, context.Background(), deployableFiles(), cfg, http.StatusCreated)

	if run.err != nil {
		t.Fatalf("HandlePush = %v, want nil: no attempt builds this commit", run.err)
	}
	if len(run.statuses) != 1 || run.statuses[0].State != "failure" || !strings.Contains(run.statuses[0].Description, "unsupported app type") {
		t.Fatalf("statuses = %+v, want one failure that gives the reason", run.statuses)
	}
}

// The failure status is the only place the user learns why nothing deployed; one
// GitHub did not take was logged and the delivery marked done (#879).
func TestHandlePush_AFailureStatusGitHubDidNotTakeIsReturned(t *testing.T) {
	files := map[string]string{"owner-repo-abc123/main.go": "package main"}

	run := runPush(t, context.Background(), files, AutoDeployConfig{}, http.StatusBadGateway)

	if run.err == nil {
		t.Fatal("HandlePush = nil, want the status error, for the delivery to be tried again")
	}
}

// A push delivered after a newer push of its branch built the older commit over
// the newer one (#879): a retry, or a delivery GitHub sent out of order. Every
// delivery checks the branch head first.
func TestHandlePush_APushTheBranchMovedPastBuildsNothing(t *testing.T) {
	for _, c := range []struct {
		name    string
		attempt int
		head    string
		builds  bool
	}{
		{"first attempt, out of order", 1, "newer", false},
		{"first attempt, branch still there", 1, "sha123", true},
		{"retry, branch moved", 2, "newer", false},
		{"retry, branch still there", 2, "sha123", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := stagingConfig()
			cfg.BranchHead = func(context.Context, PushRequest) (string, error) { return c.head, nil }
			var cancels atomic.Int32
			cfg.BuildCanceller = countingCanceller{calls: &cancels}
			ctx := webhook.ContextForAttempt(context.Background(), c.attempt)

			run := runPush(t, ctx, deployableFiles(), cfg, http.StatusCreated)

			if run.err != nil {
				t.Fatalf("HandlePush: %v", run.err)
			}
			if built := run.submitted != nil; built != c.builds {
				t.Errorf("build submitted = %v, want %v", built, c.builds)
			}
			if !c.builds && len(run.statuses) != 0 {
				t.Errorf("statuses = %+v, want none: a commit nothing builds is not deploying", run.statuses)
			}
			if !c.builds && cancels.Load() != 0 {
				t.Errorf("queued builds cancelled %d times, want 0: they belong to the newer commit", cancels.Load())
			}
		})
	}
}

type countingCanceller struct{ calls *atomic.Int32 }

func (c countingCanceller) CancelQueuedBuilds(context.Context, string, string, string) (int, error) {
	c.calls.Add(1)
	return 0, nil
}

// A retry whose branch was deleted was retried until buried: the head lookup
// answered BranchNotFoundError and it read as a transient failure (#879).
func TestHandlePush_ARetryOfAPushWhoseBranchIsGoneBuildsNothing(t *testing.T) {
	cfg := stagingConfig()
	cfg.BranchHead = func(context.Context, PushRequest) (string, error) {
		return "", &BranchNotFoundError{Owner: "owner", Repo: "repo", Ref: "main"}
	}

	run := runPush(t, webhook.ContextForAttempt(context.Background(), 2), deployableFiles(), cfg, http.StatusCreated)

	if run.err != nil || run.submitted != nil {
		t.Fatalf("HandlePush = %v, submitted %v; want nil and no build", run.err, run.submitted != nil)
	}
}

// busySubmitter answers that the environment is deploying, and counts.
type busySubmitter struct{ calls atomic.Int32 }

func (b *busySubmitter) SubmitBuildFromWebhook(context.Context, WebhookBuildRequest) error {
	b.calls.Add(1)
	return loopruntimeerrors.ErrDeployInProgress
}

// A head that could not be read while the push waited sent the commit to submit
// again unchecked, and a commit the branch had moved past could be built (#879).
func TestHandlePush_AHeadThatCannotBeReadIsNotSubmittedAgain(t *testing.T) {
	cfg := stagingConfig()
	submitter := &busySubmitter{}
	cfg.BuildSubmitter = submitter
	cfg.BusyRetryEvery, cfg.BusyWait = time.Millisecond, 50*time.Millisecond
	cfg.BranchHead = func(context.Context, PushRequest) (string, error) { return "", errors.New("GitHub answered 502") }

	run := runPush(t, context.Background(), deployableFiles(), cfg, http.StatusCreated)

	if run.err == nil {
		t.Fatal("HandlePush = nil, want the busy environment error")
	}
	if got := submitter.calls.Load(); got != 1 {
		t.Errorf("submitted %d times, want 1: no head was read to submit again", got)
	}
}

// A pull request whose source is past the platform's bounds was retried five
// times and buried, raising an operator alert for a fault of the commit (#879).
func TestPreviewDeployer_ASourcePastTheBoundsBuildsNoPreviewAndIsDone(t *testing.T) {
	svc := &fakePreviewSvc{}
	repos := &fakeRepoLookup{repos: newConnectedRepo("owner/repo", "tenant-1", "project-1", true)}
	prep := newTestDeployer(t, minimalLoopRuntimeYaml, AutoDeployConfig{SourceDownloadBytes: 64, ObjectStore: &fakeObjectUploader{}})
	d := NewPreviewDeployer(svc, repos, nil).WithBundlePreparer(prep)

	if err := d.HandlePR(context.Background(), newPREvent("opened", 7, "feat/x", "sha-big", "owner/repo")); err != nil {
		t.Fatalf("HandlePR = %v, want nil: no attempt packs this commit differently", err)
	}
	if len(svc.createCalls) != 0 {
		t.Errorf("CreatePreview called %d times, want 0", len(svc.createCalls))
	}
}

// A push that waited on a busy environment and gave way to a newer commit left a
// "Deploying to production..." status on a commit nothing builds.
func TestHandlePush_APushThatGivesWayToANewerCommitIsNotMarkedDeploying(t *testing.T) {
	cfg := stagingConfig()
	cfg.BuildSubmitter = &busySubmitter{}
	cfg.BusyRetryEvery, cfg.BusyWait = time.Millisecond, time.Second
	cfg.BranchHead = func(context.Context, PushRequest) (string, error) { return "newer", nil }

	run := runPush(t, context.Background(), deployableFiles(), cfg, http.StatusCreated)

	if run.err != nil {
		t.Fatalf("HandlePush: %v", run.err)
	}
	if len(run.statuses) != 0 {
		t.Errorf("statuses = %+v, want none", run.statuses)
	}
}

// A branch named release#1 asked GitHub for the branch "release": the "#" ended
// the path, and a 404 for that other branch read as this one being gone, which
// now ends a retried push (#879).
func TestGetHeadCommit_AsksForTheBranchAsNamed(t *testing.T) {
	var asked string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/branches/") {
			asked = r.URL.EscapedPath()
			_, _ = w.Write([]byte(`{"commit":{"sha":"abc","commit":{"message":"m"}}}`))
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"ghs_test_token","expires_at":"` + time.Now().Add(time.Hour).Format(time.RFC3339) + `"}`))
	}))
	t.Cleanup(server.Close)
	client := newTestAppClient(t, server)
	client.httpClient = redirectingClient(server.URL)

	for branch, want := range map[string]string{
		"release#1":   "/repos/owner/repo/branches/release%231",
		"feature/a?b": "/repos/owner/repo/branches/feature/a%3Fb",
	} {
		if _, err := client.GetHeadCommit(context.Background(), 1, "owner", "repo", branch); err != nil {
			t.Fatalf("GetHeadCommit(%q): %v", branch, err)
		}
		if asked != want {
			t.Errorf("GetHeadCommit(%q) asked for %q, want %q", branch, asked, want)
		}
	}
}

// The branch moved while a retry downloaded and staged its source, and the
// retry built the older commit: the head was read only before the download (#879).
func TestHandlePush_ARetryReadsTheHeadAgainBeforeItSubmits(t *testing.T) {
	cfg := stagingConfig()
	var reads atomic.Int32
	cfg.BranchHead = func(context.Context, PushRequest) (string, error) {
		if reads.Add(1) == 1 {
			return "sha123", nil
		}
		return "newer", nil
	}
	var cancels atomic.Int32
	cfg.BuildCanceller = countingCanceller{calls: &cancels}

	run := runPush(t, webhook.ContextForAttempt(context.Background(), 2), deployableFiles(), cfg, http.StatusCreated)

	if run.err != nil || run.submitted != nil || cancels.Load() != 0 {
		t.Fatalf("HandlePush = %v, submitted %v, cancels %d; want nil, no build and no cancel", run.err, run.submitted != nil, cancels.Load())
	}
}

// cancellingSubmitter takes the build, then ends the attempt's context, as a
// worker does when it loses the lease of the delivery.
type cancellingSubmitter struct{ cancel context.CancelFunc }

func (c cancellingSubmitter) SubmitBuildFromWebhook(context.Context, WebhookBuildRequest) error {
	c.cancel()
	return nil
}

// The pending status ran under a context of its own, so an attempt that lost
// its lease right after the build was in still waited up to 30 seconds on a
// slow GitHub before it let go of the delivery (#879).
func TestHandlePush_ThePendingStatusStopsWithTheAttempt(t *testing.T) {
	tarball := makeTarGz(t, deployableFiles()).Bytes()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/tarball/"):
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(tarball)
		case strings.Contains(r.URL.Path, "/statuses/"):
			select { // a GitHub that does not answer
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		default:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_test_token","expires_at":"` + time.Now().Add(time.Hour).Format(time.RFC3339) + `"}`))
		}
	}))
	t.Cleanup(server.Close)
	client := newTestAppClient(t, server)
	client.httpClient = redirectingClient(server.URL)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := stagingConfig()
	cfg.AppClient, cfg.Logger, cfg.BuildSubmitter = client, slog.Default(), cancellingSubmitter{cancel: cancel}

	start := time.Now()
	_ = NewAutoDeployer(cfg).HandlePush(ctx, PushRequest{
		RepoFullName: "owner/repo", Branch: "main", CommitSHA: "sha123", InstallationID: 1,
		TenantID: "tenant-1", ProjectName: "proj",
	})

	if took := time.Since(start); took > time.Second {
		t.Errorf("HandlePush took %s after its attempt ended, want it to stop at once", took)
	}
}
