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
	// collectAfter, when positive, collects every reference once that many
	// lookups have answered: the collector running between two resolutions.
	collectAfter int
	lookups      int
	// onLookup runs after each lookup answers, with the count so far.
	onLookup func(n int)
	// beforeLookup runs before each lookup answers, with the count so far.
	beforeLookup func(n int)
}

// anyRecordedSource is the archive every reference resolves to by default.
var anyRecordedSource = sourcearchive.Record{
	Archive:  sourcearchive.Archive{Digest: strings.Repeat("e", 64), Size: 1024},
	ObjectID: "4d3c2b1a-0f9e-4d8c-8b7a-6e5f4d3c2b1a",
	Origin:   sourcearchive.OriginUpload,
}

func newFakeSourceRegistry() *fakeSourceRegistry {
	fallback := anyRecordedSource
	return &fakeSourceRegistry{records: map[string]sourcearchive.Record{}, fallback: &fallback}
}

func (x *fakeSourceRegistry) Publish(ctx context.Context, tenantID, ref string, rec sourcearchive.Record, store func(context.Context, string) error) error {
	// A fake stores every archive under one object id.
	rec.ObjectID = "00000000-0000-4000-8000-000000000001"
	if err := store(ctx, sourcearchive.ObjectKey(tenantID, rec.Digest, rec.ObjectID)); err != nil {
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
	f.lookups++
	if f.beforeLookup != nil {
		f.beforeLookup(f.lookups)
	}
	if f.onLookup != nil {
		defer f.onLookup(f.lookups)
	}
	if f.collectAfter > 0 && f.lookups > f.collectAfter {
		return sourcearchive.Record{}, sourcearchive.ErrNotRecorded
	}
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

// The collector may remove a reference after a submission resolved it and before
// the build row names it, which is the one thing that keeps it: only the grace
// window of unused archives stood between the two. The source the build
// downloads is the one resolved after the build row exists, and a reference
// collected in between fails the build instead of handing the workflow an
// object the collector already queued for removal.
func TestSubmitBuildFailsTheBuildWhenItsSourceIsCollectedBeforeTheBuildIsRecorded(t *testing.T) {
	fakes := newOrchestratorFakes()
	fakes.sources.collectAfter = 1

	_, err := fakes.buildOrchestrator().SubmitBuild(context.Background(), defaultSubmitReq())
	if !errors.Is(err, loopruntimeerrors.ErrSourceNotFound) {
		t.Fatalf("err = %v, want ErrSourceNotFound", err)
	}
	if len(fakes.workflow.submitted) != 0 {
		t.Fatalf("submitted %d workflows for a source collected before its build was recorded", len(fakes.workflow.submitted))
	}
	if len(fakes.buildStore.builds) != 1 {
		t.Fatalf("builds = %d, want the one build row the submission created", len(fakes.buildStore.builds))
	}
	for id, b := range fakes.buildStore.builds {
		if b.Status != "FAILED" {
			t.Errorf("build %s is %s, want FAILED so the environment is not held by a build with no source", id, b.Status)
		}
	}
}

// The workflow downloads the object of the second resolution, under the
// archive's lock with the build row written, not the one the first resolution saw.
func TestSubmitBuildHandsTheWorkflowTheObjectResolvedAfterTheBuildIsRecorded(t *testing.T) {
	fakes := newOrchestratorFakes()
	req := defaultSubmitReq()
	first := sourcearchive.Record{
		Archive:  sourcearchive.Archive{Digest: strings.Repeat("d", 64), Size: 4096},
		ObjectID: "11111111-1111-4111-8111-111111111111",
		Origin:   sourcearchive.OriginUpload,
	}
	if err := fakes.sources.recordArchive(context.Background(), req.TenantID, req.CommitSHA, first); err != nil {
		t.Fatal(err)
	}
	republished := first
	republished.ObjectID = "22222222-2222-4222-8222-222222222222"
	fakes.sources.onLookup = func(n int) {
		if n == 1 {
			fakes.sources.records[req.TenantID+"/"+req.CommitSHA] = republished
		}
	}

	if _, err := fakes.buildOrchestrator().SubmitBuild(context.Background(), req); err != nil {
		t.Fatalf("SubmitBuild: %v", err)
	}
	if len(fakes.workflow.submitted) != 1 {
		t.Fatalf("submitted %d workflows, want 1", len(fakes.workflow.submitted))
	}
	if got := fakes.workflow.submitted[0].SourceObjectID; got != republished.ObjectID {
		t.Fatalf("workflow source object = %s, want %s, the one resolved after the build row", got, republished.ObjectID)
	}
}

// A reference collected and published again with other bytes between the two
// resolutions names a source the caller did not ask for: the build fails with
// SOURCE_CHANGED and no workflow is submitted.
func TestSubmitBuildFailsTheBuildWhenItsSourceChangesBeforeTheBuildIsRecorded(t *testing.T) {
	fakes := newOrchestratorFakes()
	req := defaultSubmitReq()
	first := sourcearchive.Record{
		Archive:  sourcearchive.Archive{Digest: strings.Repeat("d", 64), Size: 4096},
		ObjectID: "11111111-1111-4111-8111-111111111111",
		Origin:   sourcearchive.OriginUpload,
	}
	if err := fakes.sources.recordArchive(context.Background(), req.TenantID, req.CommitSHA, first); err != nil {
		t.Fatal(err)
	}
	other := sourcearchive.Record{
		Archive:  sourcearchive.Archive{Digest: strings.Repeat("f", 64), Size: 4096},
		ObjectID: "33333333-3333-4333-8333-333333333333",
		Origin:   sourcearchive.OriginUpload,
	}
	fakes.sources.onLookup = func(n int) {
		if n == 1 {
			fakes.sources.records[req.TenantID+"/"+req.CommitSHA] = other
		}
	}

	_, err := fakes.buildOrchestrator().SubmitBuild(context.Background(), req)
	if !errors.Is(err, loopruntimeerrors.ErrSourceChanged) {
		t.Fatalf("err = %v, want ErrSourceChanged", err)
	}
	if len(fakes.workflow.submitted) != 0 {
		t.Fatalf("submitted %d workflows for a source that changed", len(fakes.workflow.submitted))
	}
	for id, b := range fakes.buildStore.builds {
		if b.Status != "FAILED" || b.SourceDigest != first.Digest || b.SourceSize != first.Size {
			t.Errorf("build %s = %s recorded with %s (%d), want FAILED with the first archive", id, b.Status, b.SourceDigest, b.SourceSize)
		}
	}
}

// A redeploy names the archive of the build it repeats; a reference that now
// resolves to other bytes is refused before any build row exists.
func TestSubmitBuildRefusesARedeployWhoseReferenceNamesOtherBytes(t *testing.T) {
	fakes := newOrchestratorFakes()
	req := defaultSubmitReq()
	req.SourceDigest, req.SourceSize = strings.Repeat("a", 64), anyRecordedSource.Size

	_, err := fakes.buildOrchestrator().SubmitBuild(context.Background(), req)
	if !errors.Is(err, loopruntimeerrors.ErrSourceNotFound) {
		t.Fatalf("err = %v, want ErrSourceNotFound", err)
	}
	if n := len(fakes.buildStore.builds); n != 0 || len(fakes.workflow.submitted) != 0 {
		t.Fatalf("builds = %d, workflows = %d, want none", n, len(fakes.workflow.submitted))
	}
}
