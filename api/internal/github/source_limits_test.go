// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package github

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/archive"
	"github.com/getloopscale/loop-runtime/api/internal/descriptor"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// The deploy descriptor is read from the repository the push names, so its
// size is bounded like the tarball is: a descriptor larger than any real one
// is not parsed, and the commit is not deployable.
func TestAPushWithAnOversizedDescriptorIsNotBuilt(t *testing.T) {
	huge := minimalLoopRuntimeYaml + "# " + strings.Repeat("x", descriptor.MaxBytes) + "\n"
	submitter := &fakeBuildSubmitter{}
	d := newTestDeployer(t, huge, AutoDeployConfig{ObjectStore: &fakeObjectUploader{}, BuildSubmitter: submitter})

	if err := d.HandlePush(context.Background(), PushRequest{
		RepoFullName: "owner/repo", Branch: "main", CommitSHA: "sha-huge", InstallationID: 1,
		TenantID: "tenant-1", ProjectName: "my-app",
	}); err != nil {
		t.Fatalf("HandlePush: %v", err)
	}
	if submitter.submittedReq != nil {
		t.Fatal("a commit whose descriptor is past the size bound was built")
	}
}

// extractLoopRuntimeYaml reads the descriptor of a GitHub tarball the way a
// push does: the tarball is packed through the safe extractor first, and the
// descriptor is read from the validated tree.
func extractLoopRuntimeYaml(r io.Reader) (*descriptor.Descriptor, error) {
	packed, err := sourcearchive.Pack(r, 1, archive.Limits{})
	if err != nil {
		return nil, err
	}
	defer packed.Close()
	return DeployDescriptorIn(packed.Tree)
}

// A tarball past the download bound is not saved whole, packed or staged.
func TestStagingRefusesATarballPastTheDownloadBound(t *testing.T) {
	sources := newMemorySources()
	d := newTestDeployer(t, minimalLoopRuntimeYaml, AutoDeployConfig{ObjectStore: &fakeObjectUploader{}, SourceArchives: sources, SourceDownloadBytes: 64})

	_, err := d.PrepareSourceBundle(context.Background(), "owner/repo", "sha-big", 1, "tenant-1")

	if !errors.Is(err, sourcearchive.ErrArchiveTooLarge) {
		t.Fatalf("err = %v, want ErrArchiveTooLarge", err)
	}
	if len(sources.records) != 0 {
		t.Fatal("a tarball past the download bound was recorded")
	}
}

// The tree limits reach the GitHub path too, not only the upload.
func TestStagingRefusesATarballPastTheTreeLimits(t *testing.T) {
	sources, uploader := newMemorySources(), &fakeObjectUploader{}
	d := newTestDeployer(t, minimalLoopRuntimeYaml, AutoDeployConfig{ObjectStore: uploader, SourceArchives: sources, SourceTreeLimits: archive.Limits{Entries: 1}})

	err := d.HandlePush(context.Background(), PushRequest{
		RepoFullName: "owner/repo", Branch: "main", CommitSHA: "sha-many", InstallationID: 1,
		TenantID: "tenant-1", ProjectName: "my-app",
	})

	// Refused for good: the commit says why (TestHandlePush_ASourcePastTheBounds...)
	// and the push is done, not retried.
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if uploader.uploadedKey != "" || len(sources.records) != 0 {
		t.Fatal("a tarball past the tree limits was staged")
	}
}
