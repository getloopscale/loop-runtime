// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ecr"

	"github.com/getloopscale/loop-runtime/api/internal/builds"
	"github.com/getloopscale/loop-runtime/api/internal/builds/imagecheck"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/release"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// slowRegistry is an ECR that holds every image and keeps its first caller
// until release is closed, as a registry under load does.
type slowRegistry struct {
	mu      sync.Mutex
	calls   int
	asked   chan struct{}
	release chan struct{}
}

func (r *slowRegistry) DescribeImages(ctx context.Context, _ *ecr.DescribeImagesInput, _ ...func(*ecr.Options)) (*ecr.DescribeImagesOutput, error) {
	r.mu.Lock()
	r.calls++
	first := r.calls == 1
	r.mu.Unlock()
	if first {
		close(r.asked)
		select {
		case <-r.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &ecr.DescribeImagesOutput{}, nil
}

func (r *slowRegistry) BatchGetImage(context.Context, *ecr.BatchGetImageInput, ...func(*ecr.Options)) (*ecr.BatchGetImageOutput, error) {
	return &ecr.BatchGetImageOutput{}, nil
}

func (r *slowRegistry) BatchDeleteImage(context.Context, *ecr.BatchDeleteImageInput, ...func(*ecr.Options)) (*ecr.BatchDeleteImageOutput, error) {
	return &ecr.BatchDeleteImageOutput{}, nil
}

// contendedLocker serializes submissions of one environment the way the
// advisory lock does, and gives up after wait with ErrLockTimeout, as
// lock_timeout does.
type contendedLocker struct {
	wait time.Duration
	mu   sync.Mutex
	held map[string]chan struct{}
}

func (l *contendedLocker) WithLock(_ context.Context, tenant, project, env string, fn func(tx db.DBTX) error) error {
	key := tenant + ":" + project + ":" + env
	l.mu.Lock()
	sem, ok := l.held[key]
	if !ok {
		sem = make(chan struct{}, 1)
		l.held[key] = sem
	}
	l.mu.Unlock()
	select {
	case sem <- struct{}{}:
	case <-time.After(l.wait):
		return loopruntimeerrors.ErrLockTimeout
	}
	defer func() { <-sem }()
	return fn(nil)
}

// The registry check of the images a build reuses is a network call. While one
// submission waits for it, another submission of the same environment must not
// wait for the environment lock (#820).
func TestSubmitBuildAsksTheRegistryOutsideTheEnvironmentLock(t *testing.T) {
	f := newOrchestratorFakes()
	finder := &fakeSignedImageFinder{byCommit: map[string]map[string]db.ReusedImage{
		"c1": {"api": signedImage(digestAPI)},
	}}
	registry := &slowRegistry{asked: make(chan struct{}), release: make(chan struct{})}
	locker := &contendedLocker{wait: 300 * time.Millisecond, held: map[string]chan struct{}{}}
	orch := builds.NewBuildOrchestrator(builds.BuildOrchestratorDeps{
		BuildRegistry:  allowingBuildRegistry{},
		RegistryURL:    "registry.test/tenants",
		Sources:        f.sources,
		BuildStore:     f.buildStore,
		ReleaseStore:   f.releaseStore,
		EnvTargetStore: f.envTargetStore,
		EventStore:     f.eventStore,
		Workflow:       f.workflow,
		Sync:           f.sync,
		Locker:         locker,
		GitOps:         f.gitops,
		Delivery: release.NewContainerDeliveryActivator(release.ContainerDeliveryDeps{
			ReleaseStore: f.releaseStore, EnvTargetStore: f.envTargetStore, EventStore: f.eventStore,
			Sync: f.sync, Locker: f.locker, GitOps: f.gitops,
		}),
		SignedImages:  finder,
		ImageRegistry: &imagecheck.PresentImages{RegistryFor: func(string) imagecheck.ECR { return imagecheck.ECR{API: registry} }, RegistryURL: "registry.test/tenants"},
	})
	req := defaultSubmitReq()
	req.CommitSHA = "c1"

	first := make(chan error, 1)
	go func() {
		_, err := orch.SubmitBuild(context.Background(), req)
		first <- err
	}()
	select {
	case <-registry.asked:
	case err := <-first:
		t.Fatalf("the first submission ended before it asked the registry: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the first submission never asked the registry")
	}

	start := time.Now()
	_, err := orch.SubmitBuild(context.Background(), req)
	waited := time.Since(start)
	close(registry.release)
	if firstErr := <-first; firstErr != nil && err == nil {
		t.Fatalf("the first submission: %v", firstErr)
	}

	if err != nil {
		t.Fatalf("a submission of the same environment failed while the first one waited for the registry (waited %s): %v", waited, err)
	}
}

// sequenceFinder answers its n-th lookup with reads[n], and the last one after
// that. The first lookup is the read before the lock, the second the read
// under it.
type sequenceFinder struct {
	reads []map[string]db.ReusedImage
	calls int
}

func (f *sequenceFinder) FindSignedImages(context.Context, db.DBTX, string, string, string, string) (map[string]db.ReusedImage, error) {
	i := f.calls
	if i >= len(f.reads) {
		i = len(f.reads) - 1
	}
	f.calls++
	out := make(map[string]db.ReusedImage, len(f.reads[i]))
	for k, v := range f.reads[i] {
		out[k] = v
	}
	return out, nil
}

// heldRegistry is an ImageRegistry that holds the digests it lists, or fails.
type heldRegistry struct {
	digests map[string]bool
	err     error
}

func (r heldRegistry) HeldImages(_ context.Context, _ string, images map[string]db.ReusedImage) (map[string]db.ReusedImage, error) {
	if r.err != nil {
		return nil, r.err
	}
	held := map[string]db.ReusedImage{}
	for app, img := range images {
		if r.digests[img.Digest] {
			held[app] = img
		}
	}
	return held, nil
}

func orchestratorWithRegistry(f *orchestratorFakes, finder builds.SignedImageFinder, registry builds.ImageRegistry) *builds.BuildOrchestrator {
	return builds.NewBuildOrchestrator(builds.BuildOrchestratorDeps{
		BuildRegistry:  allowingBuildRegistry{},
		RegistryURL:    "registry.test/tenants",
		Sources:        f.sources,
		BuildStore:     f.buildStore,
		ReleaseStore:   f.releaseStore,
		EnvTargetStore: f.envTargetStore,
		EventStore:     f.eventStore,
		Workflow:       f.workflow,
		Sync:           f.sync,
		Locker:         f.locker,
		GitOps:         f.gitops,
		Delivery: release.NewContainerDeliveryActivator(release.ContainerDeliveryDeps{
			ReleaseStore: f.releaseStore, EnvTargetStore: f.envTargetStore, EventStore: f.eventStore,
			Sync: f.sync, Locker: f.locker, GitOps: f.gitops,
		}),
		SignedImages:  finder,
		ImageRegistry: registry,
	})
}

// reusedDigest submits req and returns the digest the stored spec of app
// reuses, or "" when the app is built again.
func reusedDigest(t *testing.T, f *orchestratorFakes, orch *builds.BuildOrchestrator, app string) string {
	t.Helper()
	req := twoAppSubmitReq("c1")
	resp, err := orch.SubmitBuild(context.Background(), req)
	if err != nil {
		t.Fatalf("SubmitBuild: %v", err)
	}
	if stored := storedSpecFor(t, f, resp.BuildID, app); stored.ReusedImage != nil {
		return stored.ReusedImage.Digest
	}
	return ""
}

// An image found both before and under the lock, with one digest, that the
// registry holds is reused.
func TestSubmitBuildReusesAnImageTheRegistryHoldsAndTheLockReadConfirms(t *testing.T) {
	f := newOrchestratorFakes()
	finder := &sequenceFinder{reads: []map[string]db.ReusedImage{{"api": signedImage(digestAPI)}}}
	orch := orchestratorWithRegistry(f, finder, heldRegistry{digests: map[string]bool{digestAPI: true}})

	if got := reusedDigest(t, f, orch, "api"); got != digestAPI {
		t.Fatalf("api reuses %q, want %q", got, digestAPI)
	}
}

// An image the registry no longer holds is built again.
func TestSubmitBuildRebuildsAnImageTheRegistryNoLongerHolds(t *testing.T) {
	f := newOrchestratorFakes()
	finder := &sequenceFinder{reads: []map[string]db.ReusedImage{{"api": signedImage(digestAPI)}}}
	orch := orchestratorWithRegistry(f, finder, heldRegistry{digests: map[string]bool{}})

	if got := reusedDigest(t, f, orch, "api"); got != "" {
		t.Fatalf("api reuses %q, an image the registry no longer holds", got)
	}
}

// An image recorded after the registry was asked was never checked, so the
// build makes it again rather than reuse an unchecked digest.
func TestSubmitBuildRebuildsAnImageRecordedAfterTheRegistryWasAsked(t *testing.T) {
	f := newOrchestratorFakes()
	finder := &sequenceFinder{reads: []map[string]db.ReusedImage{{}, {"api": signedImage(digestAPI)}}}
	orch := orchestratorWithRegistry(f, finder, heldRegistry{digests: map[string]bool{digestAPI: true}})

	if got := reusedDigest(t, f, orch, "api"); got != "" {
		t.Fatalf("api reuses %q, an image the registry was never asked about", got)
	}
}

// When the image recorded for an app changed between the two reads, the
// registry answered about the old digest only, so the build makes it again.
func TestSubmitBuildRebuildsAnImageWhoseDigestChangedUnderTheLock(t *testing.T) {
	f := newOrchestratorFakes()
	finder := &sequenceFinder{reads: []map[string]db.ReusedImage{
		{"api": signedImage(digestAPI)},
		{"api": signedImage(digestWeb)},
	}}
	orch := orchestratorWithRegistry(f, finder, heldRegistry{digests: map[string]bool{digestAPI: true, digestWeb: true}})

	if got := reusedDigest(t, f, orch, "api"); got != "" {
		t.Fatalf("api reuses %q, a digest the registry was not asked about", got)
	}
}

// A registry that does not answer fails the submission as a registry failure,
// not as a database write, and before the environment lock is taken (#820).
func TestSubmitBuildReportsAnUnansweredRegistryAsARegistryFailure(t *testing.T) {
	f := newOrchestratorFakes()
	f.locker.lockErr = errors.New("the environment lock must not be taken before the registry answers")
	finder := &sequenceFinder{reads: []map[string]db.ReusedImage{{"api": signedImage(digestAPI)}}}
	registryErr := errors.New("AccessDenied")
	orch := orchestratorWithRegistry(f, finder, heldRegistry{err: registryErr})

	_, err := orch.SubmitBuild(context.Background(), twoAppSubmitReq("c1"))

	if !errors.Is(err, registryErr) {
		t.Fatalf("SubmitBuild error = %v, want it to wrap %v", err, registryErr)
	}
	sbe, ok := builds.AsSubmitBuildError(err)
	if !ok || sbe.Stage != builds.StageCheckImageRegistry || sbe.Reason != builds.ReasonBuildSubmitRegistryUnavailable {
		t.Fatalf("SubmitBuild error = %#v, want reason %s at stage %q", err, builds.ReasonBuildSubmitRegistryUnavailable, builds.StageCheckImageRegistry)
	}
}
