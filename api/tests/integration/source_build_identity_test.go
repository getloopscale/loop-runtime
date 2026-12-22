// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/builds/buildsadapter"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// hookedSources runs a step after each resolution of the real registry, so a
// test places a collection or a republish exactly between the two resolutions
// of a submission, and a check before the second one.
type hookedSources struct {
	sourcearchive.Registry
	lookups      int
	afterLookup  func(n int)
	beforeLookup func(n int)
}

func (h *hookedSources) Lookup(ctx context.Context, tenantID, ref string) (sourcearchive.Record, error) {
	h.lookups++
	if h.beforeLookup != nil {
		h.beforeLookup(h.lookups)
	}
	rec, err := h.Registry.Lookup(ctx, tenantID, ref)
	if h.afterLookup != nil {
		h.afterLookup(h.lookups)
	}
	return rec, err
}

// buildOf reads the one build of the tenant naming commit, as committed.
func (f consistencyFixture) buildOf(t *testing.T, commit string) (status string, digest *string, size *int64) {
	t.Helper()
	if err := f.db.QueryRow(context.Background(),
		`SELECT status, source_digest, source_size FROM builds WHERE tenant_id = $1 AND commit_sha = $2`, f.tenant, commit).
		Scan(&status, &digest, &size); err != nil {
		t.Fatalf("read the build of %s: %v", commit, err)
	}
	return status, digest, size
}

func identityRecord(digest string, size int64) sourcearchive.Record {
	return sourcearchive.Record{Archive: sourcearchive.Archive{Digest: digest, Size: size}, Origin: sourcearchive.OriginGitHub}
}

// submitWithHooks runs a real submission of commit on the request pool.
func (f consistencyFixture) submitWithHooks(t *testing.T, commit string, hooks *hookedSources) (*capturedWorkflows, error) {
	t.Helper()
	ctx := dbtx.WithTenantScope(context.Background(), f.tenant)
	adapter := tenantScopedRequestPool(t, 4)
	hooks.Registry = &store.PostgresSourceArchiveStore{DB: adapter}
	workflows := &capturedWorkflows{}
	_, err := journeyOrchestrator(adapter, hooks, workflows).SubmitBuild(ctx, deploycontracts.SubmitBuildRequest{
		TenantID: f.tenant, ProjectID: "shop", Environment: "production", CommitSHA: commit,
		Apps: journeyApps(), CreatedBy: f.tenant + "-owner",
	})
	return workflows, err
}

// The reference is collected after the first resolution and published again
// with other bytes before the build row exists. The second resolution runs
// after the build row is committed, finds other bytes and fails the build,
// which keeps the archive it was recorded with.
func TestABuildWhoseSourceIsPublishedAgainWithOtherBytesFailsWithSourceChanged(t *testing.T) {
	f := newConsistencyFixture(t, "src-identity-changed")
	ctx := context.Background()
	commit := strings.Repeat("ab", 20)
	first, second := strings.Repeat("6", 64), strings.Repeat("7", 64)
	if err := f.sources.Publish(ctx, f.tenant, commit, identityRecord(first, 100), f.storeObject()); err != nil {
		t.Fatal(err)
	}
	hooks := &hookedSources{
		afterLookup: func(n int) {
			if n != 1 {
				return
			}
			if gone, err := f.sources.QueueRemoval(ctx, sourcearchive.Stored{TenantID: f.tenant, Digest: first}, unused()); err != nil || !gone {
				t.Errorf("collect the first archive: %v, %v", gone, err)
			}
			if err := f.sources.Publish(ctx, f.tenant, commit, identityRecord(second, 200), f.storeObject()); err != nil {
				t.Errorf("publish other bytes: %v", err)
			}
		},
		beforeLookup: func(n int) {
			if n != 2 {
				return
			}
			status, digest, _ := f.buildOf(t, commit)
			if status != "QUEUED" || digest == nil || *digest != first {
				t.Errorf("before the second resolution the build is %s with %v, want a committed QUEUED build of %s", status, digest, first)
			}
		},
	}

	workflows, err := f.submitWithHooks(t, commit, hooks)
	if !errors.Is(err, loopruntimeerrors.ErrSourceChanged) {
		t.Fatalf("SubmitBuild = %v, want ErrSourceChanged", err)
	}
	if len(workflows.specs) != 0 {
		t.Fatalf("a workflow was submitted for other bytes: %+v", workflows.specs)
	}
	status, digest, size := f.buildOf(t, commit)
	if status != "FAILED" || digest == nil || *digest != first || size == nil || *size != 100 {
		t.Fatalf("the build is %s with %v (%v), want FAILED with the first archive", status, digest, size)
	}
}

// The reference is collected between the two resolutions and not published
// again: the build fails with SOURCE_NOT_FOUND.
func TestABuildWhoseSourceIsCollectedBeforeItIsRecordedFails(t *testing.T) {
	f := newConsistencyFixture(t, "src-identity-collected")
	ctx := context.Background()
	commit := strings.Repeat("cd", 20)
	digest := strings.Repeat("8", 64)
	if err := f.sources.Publish(ctx, f.tenant, commit, identityRecord(digest, 100), f.storeObject()); err != nil {
		t.Fatal(err)
	}
	hooks := &hookedSources{afterLookup: func(n int) {
		if n != 1 {
			return
		}
		if gone, err := f.sources.QueueRemoval(ctx, sourcearchive.Stored{TenantID: f.tenant, Digest: digest}, unused()); err != nil || !gone {
			t.Errorf("collect the archive: %v, %v", gone, err)
		}
	}}

	workflows, err := f.submitWithHooks(t, commit, hooks)
	if !errors.Is(err, loopruntimeerrors.ErrSourceNotFound) {
		t.Fatalf("SubmitBuild = %v, want ErrSourceNotFound", err)
	}
	if len(workflows.specs) != 0 {
		t.Fatalf("a workflow was submitted with no source: %+v", workflows.specs)
	}
	if status, _, _ := f.buildOf(t, commit); status != "FAILED" {
		t.Fatalf("the build is %s, want FAILED", status)
	}
}

// The collector keeps an archive a build was recorded with. A build made
// before sources were stored names the commit and no archive: it keeps
// nothing, and its redeploy is refused, even after the commit is published
// again. A build recorded with the archive is redeployed with that archive.
func TestOnlyABuildRecordedWithAnArchiveKeepsItAndCanBeRedeployed(t *testing.T) {
	f := newConsistencyFixture(t, "src-identity-retain")
	ctx := context.Background()
	kept, legacy := strings.Repeat("ef", 20), strings.Repeat("fe", 20)
	keptDigest, legacyDigest := strings.Repeat("9", 64), strings.Repeat("0", 64)
	for commit, digest := range map[string]string{kept: keptDigest, legacy: legacyDigest} {
		if err := f.sources.Publish(ctx, f.tenant, commit, identityRecord(digest, 100), f.storeObject()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.submitWithHooks(t, kept, &hookedSources{}); err != nil {
		t.Fatalf("SubmitBuild: %v", err)
	}
	var keptBuild string
	if err := f.db.QueryRow(ctx, `UPDATE builds SET status = 'SUCCEEDED' WHERE tenant_id = $1 AND commit_sha = $2 RETURNING id`, f.tenant, kept).Scan(&keptBuild); err != nil {
		t.Fatal(err)
	}
	const legacyBuild = "bld-src-identity-legacy"
	if _, err := f.db.Exec(ctx, `INSERT INTO builds (id, tenant_id, project_id, environment, status, correlation_id, created_by, commit_sha, cell_id)
		VALUES ($1, $2, 'shop', 'staging', 'SUCCEEDED', 'corr', 'user', $3, 'cell-0')`, legacyBuild, f.tenant, legacy); err != nil {
		t.Fatal(err)
	}

	if gone, err := f.sources.QueueRemoval(ctx, sourcearchive.Stored{TenantID: f.tenant, Digest: keptDigest}, unused()); err != nil || gone {
		t.Fatalf("collect the archive a build was recorded with = %v, %v, want kept", gone, err)
	}
	if gone, err := f.sources.QueueRemoval(ctx, sourcearchive.Stored{TenantID: f.tenant, Digest: legacyDigest}, unused()); err != nil || !gone {
		t.Fatalf("collect the archive only a build with no recorded archive names = %v, %v, want collected", gone, err)
	}

	adapter := buildsadapter.BuildOrchestratorAdapter{BuildStore: store.NewBuildStoreSqlc(tenantScopedRequestPool(t, 2))}
	scoped := dbtx.WithTenantScope(ctx, f.tenant)
	src, err := adapter.GetRedeploySource(scoped, f.tenant, keptBuild)
	if err != nil || src.SourceDigest != keptDigest || src.SourceSize != 100 {
		t.Fatalf("redeploy source of a recorded build = %+v, %v, want archive %s of 100 bytes", src, err, keptDigest)
	}
	if err := f.sources.Publish(ctx, f.tenant, legacy, identityRecord(legacyDigest, 100), f.storeObject()); err != nil {
		t.Fatal(err)
	}
	src, err = adapter.GetRedeploySource(scoped, f.tenant, legacyBuild)
	if err != nil || src.SourceDigest != "" || src.SourceSize != 0 {
		t.Fatalf("redeploy source of a build made before sources were stored = %+v, %v, want no archive", src, err)
	}
}
