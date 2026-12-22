// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package preview

import (
	"context"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
)

// The preview's build is submitted with the archive the webhook staged, so the
// orchestrator refuses it when the commit resolves to other bytes.
func TestAPreviewBuildCarriesTheIdentityOfTheStagedArchive(t *testing.T) {
	var submitted deploycontracts.SubmitBuildRequest
	builds := &previewFakeBuilds{submitFn: func(_ context.Context, req deploycontracts.SubmitBuildRequest) (*deploycontracts.SubmitBuildResponse, error) {
		submitted = req
		return &deploycontracts.SubmitBuildResponse{BuildID: "build-fake"}, nil
	}}
	svc, err := NewPreviewService(PreviewServiceDeps{Store: &previewFakeStore{}, Builds: builds})
	if err != nil {
		t.Fatal(err)
	}
	req := newRequest()
	req.SourceDigest, req.SourceSize = "aaaa", 7

	if _, err := svc.CreatePreview(context.Background(), req); err != nil {
		t.Fatalf("CreatePreview: %v", err)
	}

	if submitted.SourceDigest != "aaaa" || submitted.SourceSize != 7 {
		t.Fatalf("build submitted with %q (%d bytes), want aaaa (7)", submitted.SourceDigest, submitted.SourceSize)
	}
}
