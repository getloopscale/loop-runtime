// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/reports"
)

// Shared reports live in their tenant: the author's routes run on the request
// pool, scoped to the caller's tenant, and see no other tenant's report. A
// report shared with someone outside the tenant is opened on the worker pool,
// the only one the cross-tenant read policy of migration 000072 admits.
//
//	DATABASE_URL=<loop_runtime_api> LOOP_RUNTIME_WORKER_DATABASE_URL=<loop_runtime_worker> \
//	LOOP_RUNTIME_OWNER_DATABASE_URL=<loop-runtime> go test ./tests/integration/ -run Report -v
const (
	reportOwner   = "rls-report-uid"
	reportTenantA = "tn-rls-report-a"
	reportTenantB = "tn-rls-report-b"
)

func reportSeed(t *testing.T) {
	t.Helper()
	seed := openSeed(t)
	// Deleting the tenants removes their reports and invites (ON DELETE CASCADE).
	projectCapSeed(t, seed, reportOwner, "acct-rls-report", reportTenantA, reportTenantB, "starter")
	t.Cleanup(func() { projectCapCleanup(t, seed, reportOwner) })
}

func reportFixture(id, tenant string) reports.Report {
	return reports.Report{
		ID: id, TenantID: tenant, AuthorID: "user-ana", AuthorEmail: "ana@acme.dev", Title: "Q4 sales",
		Visibility: reports.VisibilityPrivate, Version: 1, SizeBytes: 42, FileCount: 2,
	}
}

func TestReportStoreKeepsEachReportInItsTenant(t *testing.T) {
	reportSeed(t)
	requireIsolatedRequestRole(t)
	reportStore := store.NewReportStoreSqlc(tenantScopedRequestPool(t, 2))
	inA := dbtx.WithTenantScope(context.Background(), reportTenantA)
	inB := dbtx.WithTenantScope(context.Background(), reportTenantB)
	const id = "rpt-0000000000000a01"

	if err := reportStore.Create(inA, reportFixture(id, reportTenantA)); err != nil {
		t.Fatalf("create in tenant A: %v", err)
	}
	if err := reportStore.SetInvites(inA, reportTenantA, id, []string{"bia@globex.dev", "caio@globex.dev"}); err != nil {
		t.Fatalf("invite: %v", err)
	}
	got, err := reportStore.Get(inA, reportTenantA, id)
	if err != nil || got.Title != "Q4 sales" || strings.Join(got.Invites, ",") != "bia@globex.dev,caio@globex.dev" {
		t.Fatalf("get in tenant A = %+v, %v", got, err)
	}

	// Another tenant, even naming tenant A in the query, sees nothing.
	if _, err := reportStore.Get(inB, reportTenantA, id); !errors.Is(err, reports.ErrNotFound) {
		t.Errorf("tenant B read tenant A's report: err = %v, want ErrNotFound", err)
	}
	if err := reportStore.Update(inB, reportTenantA, id, "taken", reports.VisibilityPublic); !errors.Is(err, reports.ErrNotFound) {
		t.Errorf("tenant B updated tenant A's report: err = %v, want ErrNotFound", err)
	}
	if err := reportStore.Delete(inB, reportTenantA, id); !errors.Is(err, reports.ErrNotFound) {
		t.Errorf("tenant B deleted tenant A's report: err = %v, want ErrNotFound", err)
	}
	if n, err := reportStore.CountByTenant(inA, reportTenantA); err != nil || n != 1 {
		t.Errorf("count in tenant A = %d, %v; want 1", n, err)
	}
}

func TestReportFinderOpensASharedReportOnlyOnTheWorkerPool(t *testing.T) {
	reportSeed(t)
	requireIsolatedRequestRole(t)
	requestPool := tenantScopedRequestPool(t, 2)
	inA := dbtx.WithTenantScope(context.Background(), reportTenantA)
	const id = "rpt-0000000000000a02"
	reportStore := store.NewReportStoreSqlc(requestPool)
	if err := reportStore.Create(inA, reportFixture(id, reportTenantA)); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := reportStore.SetInvites(inA, reportTenantA, id, []string{"caio@globex.dev"}); err != nil {
		t.Fatalf("invite: %v", err)
	}

	found, err := store.NewReportFinderSqlc(&db.PgxAdapter{Pool: workerPool(t)}).Find(context.Background(), id)
	if err != nil || found.TenantID != reportTenantA || strings.Join(found.Invites, ",") != "caio@globex.dev" {
		t.Fatalf("find on the worker pool = %+v, %v; want tenant A's report with its invite", found, err)
	}

	inB := dbtx.WithTenantScope(context.Background(), reportTenantB)
	if _, err := store.NewReportFinderSqlc(requestPool).Find(inB, id); !errors.Is(err, reports.ErrNotFound) {
		t.Errorf("find on the request pool scoped to tenant B: err = %v, want ErrNotFound", err)
	}
}

func TestReportVersionMovesOnlyFromTheVersionThePublishStartedFrom(t *testing.T) {
	reportSeed(t)
	requireIsolatedRequestRole(t)
	reportStore := store.NewReportStoreSqlc(tenantScopedRequestPool(t, 2))
	inA := dbtx.WithTenantScope(context.Background(), reportTenantA)
	const id = "rpt-0000000000000a03"
	if err := reportStore.Create(inA, reportFixture(id, reportTenantA)); err != nil {
		t.Fatalf("create: %v", err)
	}

	if err := reportStore.SetVersion(inA, reportTenantA, id, 1, 2, 10, 1); err != nil {
		t.Fatalf("1 -> 2: %v", err)
	}
	if err := reportStore.SetVersion(inA, reportTenantA, id, 1, 2, 10, 1); !errors.Is(err, reports.ErrVersionMoved) {
		t.Errorf("a second publish from version 1: err = %v, want ErrVersionMoved", err)
	}
	if err := reportStore.SetVersion(inA, reportTenantA, "rpt-00000000000000ff", 1, 2, 10, 1); !errors.Is(err, reports.ErrNotFound) {
		t.Errorf("unknown report: err = %v, want ErrNotFound", err)
	}
}
