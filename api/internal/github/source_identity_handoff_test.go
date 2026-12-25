// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package github

import (
	"context"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// The push packs the archive and knows its digest and size before it submits
// the build. The submission carries them, so a commit republished with other
// bytes between the staging and the build's first resolution is refused there
// instead of building the new bytes with the descriptor of the old ones.
func TestAPushSubmitsTheIdentityOfTheArchiveItPacked(t *testing.T) {
	sources, submitter := newMemorySources(), &fakeBuildSubmitter{}
	d := newTestDeployer(t, minimalLoopRuntimeYaml, AutoDeployConfig{
		ObjectStore: &fakeObjectUploader{}, SourceArchives: sources, BuildSubmitter: submitter,
	})

	if err := d.HandlePush(context.Background(), PushRequest{
		RepoFullName: "owner/repo", Branch: "main", CommitSHA: "abc123def456", InstallationID: 1,
		TenantID: "tenant-1", ProjectName: "my-app",
	}); err != nil {
		t.Fatalf("HandlePush: %v", err)
	}

	staged := sources.recorded(t, "abc123def456")
	got := submitter.submittedReq
	if got == nil || got.SourceDigest != staged.Digest || got.SourceSize != staged.Size {
		t.Fatalf("submitted %+v, want the digest %s and size %d of the staged archive", got, staged.Digest, staged.Size)
	}
}

// The preview's staging reports the archive it staged, for the same reason.
func TestPreparingAPreviewReturnsTheIdentityOfTheStagedArchive(t *testing.T) {
	sources := newMemorySources()
	d := newTestDeployer(t, minimalLoopRuntimeYaml, AutoDeployConfig{ObjectStore: &fakeObjectUploader{}, SourceArchives: sources})

	prepared, err := d.PrepareSourceBundle(context.Background(), "owner/repo", "sha-preview", 1, "tenant-1")
	if err != nil {
		t.Fatalf("PrepareSourceBundle: %v", err)
	}

	staged := sources.recorded(t, "sha-preview")
	if prepared.Archive.Digest != staged.Digest || prepared.Archive.Size != staged.Size {
		t.Fatalf("prepared %+v, want the staged archive %s (%d bytes)", prepared.Archive, staged.Digest, staged.Size)
	}
}

type stagedSourcePreparer struct{ archive sourcearchive.Archive }

func (p stagedSourcePreparer) PrepareSourceBundle(context.Context, string, string, int64, string) (PreparedSource, error) {
	return PreparedSource{Archive: p.archive}, nil
}

// The preview deployer hands the staged archive to the preview service.
func TestAPreviewIsCreatedWithTheIdentityOfTheStagedArchive(t *testing.T) {
	svc := &fakePreviewSvc{}
	repos := &fakeRepoLookup{repos: newConnectedRepo("acme/api", "tn-1", "api", true)}
	staged := sourcearchive.Archive{Digest: "aaaa", Size: 7}
	d := NewPreviewDeployer(svc, repos, nil).WithBundlePreparer(stagedSourcePreparer{archive: staged})

	if err := d.HandlePR(context.Background(), newPREvent("opened", 42, "feat/x", "deadbeef1234", "acme/api")); err != nil {
		t.Fatalf("HandlePR: %v", err)
	}

	if len(svc.createCalls) != 1 {
		t.Fatalf("CreatePreview called %d times", len(svc.createCalls))
	}
	if got := svc.createCalls[0]; got.SourceDigest != staged.Digest || got.SourceSize != staged.Size {
		t.Fatalf("preview requested with %q (%d bytes), want %q (%d)", got.SourceDigest, got.SourceSize, staged.Digest, staged.Size)
	}
	var _ ports.CreatePreviewRequest = svc.createCalls[0]
}
