// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/artifacts"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
)

// Shared artifacts live in their tenant: the author's routes run on the request
// pool, scoped to the caller's tenant, and see no other tenant's artifact. A
// artifact shared with someone outside the tenant is opened on the worker pool,
// the only one the cross-tenant read policy of migration 000072 admits.
//
//	DATABASE_URL=<loop_runtime_api> LOOP_RUNTIME_WORKER_DATABASE_URL=<loop_runtime_worker> \
//	LOOP_RUNTIME_OWNER_DATABASE_URL=<loop-runtime> go test ./tests/integration/ -run Artifact -v
const (
	artifactOwner   = "rls-artifact-uid"
	artifactTenantA = "tn-rls-artifact-a"
	artifactTenantB = "tn-rls-artifact-b"
)

func artifactSeed(t *testing.T) {
	t.Helper()
	seed := openSeed(t)
	// Deleting the tenants removes their artifacts and invites (ON DELETE CASCADE).
	projectCapSeed(t, seed, artifactOwner, "acct-rls-artifact", artifactTenantA, artifactTenantB, "starter")
	t.Cleanup(func() { projectCapCleanup(t, seed, artifactOwner) })
}

func artifactFixture(id, tenant string) artifacts.Artifact {
	return artifacts.Artifact{
		ID: id, TenantID: tenant, AuthorID: "user-ana", AuthorEmail: "ana@acme.dev", Title: "Q4 sales",
		Visibility: artifacts.VisibilityPrivate, Version: 1, SizeBytes: 42, FileCount: 2,
	}
}

func TestArtifactStoreKeepsEachArtifactInItsTenant(t *testing.T) {
	artifactSeed(t)
	requireIsolatedRequestRole(t)
	artifactStore := store.NewArtifactStoreSqlc(tenantScopedRequestPool(t, 2))
	inA := dbtx.WithTenantScope(context.Background(), artifactTenantA)
	inB := dbtx.WithTenantScope(context.Background(), artifactTenantB)
	const id = "art-0000000000000a01"

	if err := artifactStore.Create(inA, artifactFixture(id, artifactTenantA)); err != nil {
		t.Fatalf("create in tenant A: %v", err)
	}
	if err := artifactStore.SetInvites(inA, artifactTenantA, id, []string{"bia@globex.dev", "caio@globex.dev"}); err != nil {
		t.Fatalf("invite: %v", err)
	}
	got, err := artifactStore.Get(inA, artifactTenantA, id)
	if err != nil || got.Title != "Q4 sales" || strings.Join(got.Invites, ",") != "bia@globex.dev,caio@globex.dev" {
		t.Fatalf("get in tenant A = %+v, %v", got, err)
	}

	// Another tenant, even naming tenant A in the query, sees nothing.
	if _, err := artifactStore.Get(inB, artifactTenantA, id); !errors.Is(err, artifacts.ErrNotFound) {
		t.Errorf("tenant B read tenant A's artifact: err = %v, want ErrNotFound", err)
	}
	if err := artifactStore.Update(inB, artifactTenantA, id, "taken", artifacts.VisibilityPublic); !errors.Is(err, artifacts.ErrNotFound) {
		t.Errorf("tenant B updated tenant A's artifact: err = %v, want ErrNotFound", err)
	}
	if err := artifactStore.Delete(inB, artifactTenantA, id); !errors.Is(err, artifacts.ErrNotFound) {
		t.Errorf("tenant B deleted tenant A's artifact: err = %v, want ErrNotFound", err)
	}
	if n, err := artifactStore.CountByTenant(inA, artifactTenantA); err != nil || n != 1 {
		t.Errorf("count in tenant A = %d, %v; want 1", n, err)
	}
}

func TestArtifactFinderOpensASharedArtifactOnlyOnTheWorkerPool(t *testing.T) {
	artifactSeed(t)
	requireIsolatedRequestRole(t)
	requestPool := tenantScopedRequestPool(t, 2)
	inA := dbtx.WithTenantScope(context.Background(), artifactTenantA)
	const id = "art-0000000000000a02"
	artifactStore := store.NewArtifactStoreSqlc(requestPool)
	if err := artifactStore.Create(inA, artifactFixture(id, artifactTenantA)); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := artifactStore.SetInvites(inA, artifactTenantA, id, []string{"caio@globex.dev"}); err != nil {
		t.Fatalf("invite: %v", err)
	}

	found, err := store.NewArtifactFinderSqlc(&db.PgxAdapter{Pool: workerPool(t)}).Find(context.Background(), id)
	if err != nil || found.TenantID != artifactTenantA || strings.Join(found.Invites, ",") != "caio@globex.dev" {
		t.Fatalf("find on the worker pool = %+v, %v; want tenant A's artifact with its invite", found, err)
	}

	inB := dbtx.WithTenantScope(context.Background(), artifactTenantB)
	if _, err := store.NewArtifactFinderSqlc(requestPool).Find(inB, id); !errors.Is(err, artifacts.ErrNotFound) {
		t.Errorf("find on the request pool scoped to tenant B: err = %v, want ErrNotFound", err)
	}
}

func TestArtifactVersionMovesOnlyFromTheVersionThePublishStartedFrom(t *testing.T) {
	artifactSeed(t)
	requireIsolatedRequestRole(t)
	artifactStore := store.NewArtifactStoreSqlc(tenantScopedRequestPool(t, 2))
	inA := dbtx.WithTenantScope(context.Background(), artifactTenantA)
	const id = "art-0000000000000a03"
	if err := artifactStore.Create(inA, artifactFixture(id, artifactTenantA)); err != nil {
		t.Fatalf("create: %v", err)
	}

	if err := artifactStore.SetVersion(inA, artifactTenantA, id, 1, 2, 10, 1); err != nil {
		t.Fatalf("1 -> 2: %v", err)
	}
	if err := artifactStore.SetVersion(inA, artifactTenantA, id, 1, 2, 10, 1); !errors.Is(err, artifacts.ErrVersionMoved) {
		t.Errorf("a second publish from version 1: err = %v, want ErrVersionMoved", err)
	}
	if err := artifactStore.SetVersion(inA, artifactTenantA, "art-00000000000000ff", 1, 2, 10, 1); !errors.Is(err, artifacts.ErrNotFound) {
		t.Errorf("unknown artifact: err = %v, want ErrNotFound", err)
	}
}
