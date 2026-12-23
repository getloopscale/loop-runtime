// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"errors"
	"github.com/getloopscale/loop-runtime/pkg/naming"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// fakeImageSizeCap refuses the apps named in refuse and records what it was asked.
type fakeImageSizeCap struct {
	mu     sync.Mutex
	refuse map[string]string
	err    error
	asked  []string
	reused map[string]bool
}

func (f *fakeImageSizeCap) Check(_ context.Context, _ string, _ naming.ProjectRef, app, digest string, reused bool) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, app+"@"+digest)
	if f.reused == nil {
		f.reused = map[string]bool{}
	}
	f.reused[app] = reused
	return f.refuse[app], f.err
}

func imageSizeBuild(t *testing.T, id string, apps ...db.BuildAppSpec) (*reconcileLoopFakes, *db.Build) {
	t.Helper()
	fakes := newReconcileLoopFakes()
	b := defaultBuild(id, string(statemachine.BuildRunning))
	fakes.buildStore.builds[b.ID] = b
	fakes.buildStore.apps[b.ID] = apps
	return fakes, b
}

// An image over the plan's cap fails the build with the cap's refusal, and no release is
// made: the app keeps serving the release it has (#681).
func TestOnWorkflowSucceeded_AnImageOverTheCapFailsTheBuildBeforeTheRelease(t *testing.T) {
	// Arrange
	fakes, b := imageSizeBuild(t, "bld-size", db.BuildAppSpec{Name: "api", Type: "server", Port: 3000})
	refusal := `The image of app "api" is 1.10 GiB, over the 1.00 GiB image size limit of the Starter plan.`
	sizeCap := &fakeImageSizeCap{refuse: map[string]string{"api": refusal}}
	loop := fakes.buildLoop(BuildReconcileLoopConfig{})
	loop.WithImageSizeCap(sizeCap)

	// Act
	loop.onWorkflowSucceeded(context.Background(), b, succeededStatusWithDigests("api"))

	// Assert
	fakes.orch.mu.Lock()
	calls := fakes.orch.onBuildCompletedCalls
	fakes.orch.mu.Unlock()
	if calls != 0 {
		t.Errorf("OnBuildCompleted called %d times; an image over the cap must not be released", calls)
	}
	got := fakes.buildStore.builds[b.ID]
	if got.Status != string(statemachine.BuildFailed) {
		t.Fatalf("build status = %q, want FAILED", got.Status)
	}
	if !strings.Contains(got.ErrorMessage, refusal) {
		t.Errorf("build error = %q, want the cap's refusal %q", got.ErrorMessage, refusal)
	}
	if len(sizeCap.asked) != 1 || !strings.HasPrefix(sizeCap.asked[0], "api@sha256:") {
		t.Errorf("the cap was asked %v, want the api image by digest", sizeCap.asked)
	}
}

// Under the cap the build goes on to its release.
func TestOnWorkflowSucceeded_AnImageUnderTheCapIsReleased(t *testing.T) {
	fakes, b := imageSizeBuild(t, "bld-size-ok", db.BuildAppSpec{Name: "api", Type: "server", Port: 3000})
	loop := fakes.buildLoop(BuildReconcileLoopConfig{})
	loop.WithImageSizeCap(&fakeImageSizeCap{})

	loop.onWorkflowSucceeded(context.Background(), b, succeededStatusWithDigests("api"))

	fakes.orch.mu.Lock()
	defer fakes.orch.mu.Unlock()
	if fakes.orch.onBuildCompletedCalls != 1 {
		t.Fatalf("OnBuildCompleted called %d times, want 1 (build: %s)", fakes.orch.onBuildCompletedCalls, fakes.buildStore.builds[b.ID].ErrorMessage)
	}
}

// An image the cap cannot measure fails the build: an image of unknown size is not
// released.
func TestOnWorkflowSucceeded_AnImageThatCannotBeMeasuredFailsTheBuild(t *testing.T) {
	fakes, b := imageSizeBuild(t, "bld-size-err", db.BuildAppSpec{Name: "api", Type: "server", Port: 3000})
	loop := fakes.buildLoop(BuildReconcileLoopConfig{})
	loop.WithImageSizeCap(&fakeImageSizeCap{err: errors.New("describe: connection refused")})

	loop.onWorkflowSucceeded(context.Background(), b, succeededStatusWithDigests("api"))

	got := fakes.buildStore.builds[b.ID]
	if got.Status != string(statemachine.BuildFailed) {
		t.Fatalf("build status = %q, want FAILED", got.Status)
	}
	if !strings.Contains(got.ErrorMessage, "size") {
		t.Errorf("build error = %q, want it to say the image size could not be checked", got.ErrorMessage)
	}
}

// A reused image is checked too, marked as reused so the cap does not delete it: a tenant
// that moved to a smaller plan cannot release an image over the new cap by reusing it.
func TestOnWorkflowSucceeded_AReusedImageIsCheckedAsReused(t *testing.T) {
	reused := db.ReusedImage{Digest: "sha256:" + strings.Repeat("c", 64), Signature: "registry.test/sig@sha256:cccc", SignedAt: time.Now()}
	fakes, b := imageSizeBuild(t, "bld-size-reuse",
		db.BuildAppSpec{Name: "api", Type: "server", Port: 3000, ReusedImage: &reused},
		db.BuildAppSpec{Name: "web", Type: "server", Port: 3001})
	sizeCap := &fakeImageSizeCap{refuse: map[string]string{"api": "over the cap"}}
	loop := fakes.buildLoop(BuildReconcileLoopConfig{})
	loop.WithImageSizeCap(sizeCap)

	loop.onWorkflowSucceeded(context.Background(), b, succeededStatusWithDigests("web"))

	if got := sizeCap.reused; !got["api"] || got["web"] {
		t.Errorf("checked as reused = %v, want api reused and web built", got)
	}
	if got := fakes.buildStore.builds[b.ID]; got.Status != string(statemachine.BuildFailed) || !strings.Contains(got.ErrorMessage, "over the cap") {
		t.Errorf("build = %s %q, want FAILED with the cap's refusal", got.Status, got.ErrorMessage)
	}
}

// A built image without a digest cannot be measured: the build fails.
func TestOnWorkflowSucceeded_ABuiltImageWithoutADigestFailsTheBuild(t *testing.T) {
	fakes, b := imageSizeBuild(t, "bld-size-nodigest", db.BuildAppSpec{Name: "api", Type: "server", Port: 3000})
	sizeCap := &fakeImageSizeCap{}
	loop := fakes.buildLoop(BuildReconcileLoopConfig{})
	loop.WithImageSizeCap(sizeCap)

	loop.onWorkflowSucceeded(context.Background(), b, succeededStatusWithDigests())

	if got := fakes.buildStore.builds[b.ID].Status; got != string(statemachine.BuildFailed) {
		t.Fatalf("build status = %q, want FAILED", got)
	}
	if len(sizeCap.asked) != 0 {
		t.Errorf("the cap was asked %v without a digest", sizeCap.asked)
	}
}
