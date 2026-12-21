// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// fakeSourceRegistry is a tenant's recorded source references in memory. With
// a fallback, every reference not recorded resolves to it, which is what the
// tests about other parts of a submission need.
type fakeSourceRegistry struct {
	records  map[string]sourcearchive.Record // "tenant/ref"
	fallback *sourcearchive.Record
}

// anyRecordedSource is the archive every reference resolves to by default.
var anyRecordedSource = sourcearchive.Record{
	Archive: sourcearchive.Archive{Digest: strings.Repeat("e", 64), Size: 1024},
	Origin:  sourcearchive.OriginUpload,
}

func newFakeSourceRegistry() *fakeSourceRegistry {
	fallback := anyRecordedSource
	return &fakeSourceRegistry{records: map[string]sourcearchive.Record{}, fallback: &fallback}
}

func (x *fakeSourceRegistry) Publish(ctx context.Context, tenantID, ref string, rec sourcearchive.Record, store func(context.Context) error) error {
	if err := store(ctx); err != nil {
		return err
	}
	return x.recordArchive(ctx, tenantID, ref, rec)
}

func (f *fakeSourceRegistry) recordArchive(_ context.Context, tenantID, ref string, rec sourcearchive.Record) error {
	key := tenantID + "/" + ref
	if kept, ok := f.records[key]; ok && kept.Archive != rec.Archive {
		return sourcearchive.ErrReferenceConflict
	}
	f.records[key] = rec
	return nil
}

func (f *fakeSourceRegistry) Lookup(_ context.Context, tenantID, ref string) (sourcearchive.Record, error) {
	if rec, ok := f.records[tenantID+"/"+ref]; ok {
		return rec, nil
	}
	if f.fallback != nil {
		return *f.fallback, nil
	}
	return sourcearchive.Record{}, sourcearchive.ErrNotRecorded
}

// The build downloads the archive its source reference resolves to and checks
// that digest and size, so the submitted workflow must carry both.
func TestSubmitBuildHandsTheWorkflowTheRecordedArchive(t *testing.T) {
	fakes := newOrchestratorFakes()
	req := defaultSubmitReq()
	recorded := sourcearchive.Archive{Digest: strings.Repeat("d", 64), Size: 4096}
	if err := fakes.sources.recordArchive(context.Background(), req.TenantID, req.CommitSHA, sourcearchive.Record{Archive: recorded, Origin: sourcearchive.OriginUpload}); err != nil {
		t.Fatal(err)
	}

	if _, err := fakes.buildOrchestrator().SubmitBuild(context.Background(), req); err != nil {
		t.Fatalf("SubmitBuild: %v", err)
	}
	if len(fakes.workflow.submitted) != 1 {
		t.Fatalf("submitted %d workflows, want 1", len(fakes.workflow.submitted))
	}
	spec := fakes.workflow.submitted[0]
	if spec.SourceDigest != recorded.Digest || spec.SourceSize != recorded.Size {
		t.Fatalf("workflow source = %s (%d bytes), want %s (%d bytes)", spec.SourceDigest, spec.SourceSize, recorded.Digest, recorded.Size)
	}
}

// A reference with no archive has nothing to build: the deploy is refused before
// a build row or a workflow exists, with an answer the client can act on.
func TestSubmitBuildRefusesASourceWithNoArchive(t *testing.T) {
	fakes := newOrchestratorFakes()
	fakes.sources.fallback = nil

	_, err := fakes.buildOrchestrator().SubmitBuild(context.Background(), defaultSubmitReq())
	if !errors.Is(err, loopruntimeerrors.ErrSourceNotFound) {
		t.Fatalf("err = %v, want ErrSourceNotFound", err)
	}
	if len(fakes.workflow.submitted) != 0 {
		t.Fatalf("submitted %d workflows for a source with no archive", len(fakes.workflow.submitted))
	}
	if n := len(fakes.buildStore.builds); n != 0 {
		t.Fatalf("created %d builds for a source with no archive", n)
	}
}
