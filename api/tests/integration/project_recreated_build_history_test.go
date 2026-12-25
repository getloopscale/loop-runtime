// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"database/sql"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// A build belongs to the project that existed when it was submitted, not to
// whichever project carries the same name later. builds.project_id holds the
// project name, so before builds referenced the project row a project deleted
// and recreated under its old name listed the deleted project's builds as its
// own: the preprod sample journey read a FAILED build of a deleted project as
// the newest deploy of the new one (#908).
//
//	DATABASE_URL=<loop_runtime_api> LOOP_RUNTIME_WORKER_DATABASE_URL=<loop_runtime_worker> \
//	  go test ./tests/integration/ -run RecreatedProject -v
const (
	recreatedOwner   = "rcp-uid"
	recreatedAccount = "acct-rcp"
	recreatedTenant  = "tn-rcp-a"
	recreatedOther   = "tn-rcp-b"
	recreatedName    = "sample"
	recreatedEnv     = "production"
)

type recreatedProjectFixture struct {
	projects *store.PostgresProjectStore
	builds   *store.BuildStoreSqlc
	seed     *sql.DB
}

func newRecreatedProjectFixture(t *testing.T) recreatedProjectFixture {
	t.Helper()
	_ = testPool(t) // skips when PostgreSQL is unreachable
	seed, err := sql.Open("pgx", seedDBURL())
	if err != nil {
		t.Fatalf("open seed DB: %v", err)
	}
	t.Cleanup(func() { _ = seed.Close() })
	cleanupBuilds := func() {
		if _, err := seed.Exec(`DELETE FROM builds WHERE tenant_id IN ($1, $2)`, recreatedTenant, recreatedOther); err != nil {
			t.Errorf("cleanup builds: %v", err)
		}
	}
	cleanupBuilds()
	projectCapSeed(t, seed, recreatedOwner, recreatedAccount, recreatedTenant, recreatedOther, "starter")
	t.Cleanup(func() { cleanupBuilds(); projectCapCleanup(t, seed, recreatedOwner) })

	// Both stores run on the request pool, scoped to the caller, as main wires them.
	return recreatedProjectFixture{
		projects: &store.PostgresProjectStore{DB: scopedRequestPool(t)},
		builds:   store.NewBuildStoreSqlc(scopedRequestPool(t)),
		seed:     seed,
	}
}

func (f recreatedProjectFixture) createProject(t *testing.T) ports.ProjectResult {
	t.Helper()
	p, err := f.projects.CreateProject(asTenant(recreatedTenant), ports.CreateProjectInput{
		TenantID: recreatedTenant, Name: recreatedName, CreatedBy: recreatedOwner,
	})
	if err != nil {
		t.Fatalf("create project %s: %v", recreatedName, err)
	}
	return p
}

// submitBuild inserts a build the way the deploy flow does: the project row is
// ensured first, then the build is created under the project name.
func (f recreatedProjectFixture) submitBuild(t *testing.T, status string) string {
	t.Helper()
	ctx := asTenant(recreatedTenant)
	if err := f.projects.EnsureProject(ctx, nil, recreatedTenant, recreatedName, recreatedOwner); err != nil {
		t.Fatalf("ensure project: %v", err)
	}
	b := &db.Build{
		TenantID: recreatedTenant, ProjectID: recreatedName, Environment: recreatedEnv,
		CreatedBy: recreatedOwner, CorrelationID: "corr-rcp",
	}
	if err := f.builds.Create(ctx, nil, b); err != nil {
		t.Fatalf("create build: %v", err)
	}
	if _, err := f.seed.Exec(`UPDATE builds SET status = $1, finished_at = now() WHERE id = $2`, status, b.ID); err != nil {
		t.Fatalf("finish build %s as %s: %v", b.ID, status, err)
	}
	return b.ID
}

func (f recreatedProjectFixture) deleteProject(t *testing.T, p ports.ProjectResult) {
	t.Helper()
	if err := f.projects.DeleteProject(asTenant(recreatedTenant), recreatedTenant, p.ID); err != nil {
		t.Fatalf("delete project: %v", err)
	}
}

func buildIDs(builds []db.Build) []string {
	ids := make([]string, 0, len(builds))
	for _, b := range builds {
		ids = append(ids, b.ID)
	}
	return ids
}

func TestRecreatedProjectStartsWithNoBuilds(t *testing.T) {
	f := newRecreatedProjectFixture(t)
	ctx := asTenant(recreatedTenant)
	deleted := f.createProject(t)
	f.submitBuild(t, "FAILED")
	f.deleteProject(t, deleted)

	f.createProject(t)

	for _, env := range []string{"", recreatedEnv} {
		builds, total, err := f.builds.ListByProjectAndEnv(ctx, recreatedTenant, recreatedName, env, 20, 0)
		if err != nil {
			t.Fatalf("list builds (env %q): %v", env, err)
		}
		if len(builds) != 0 || total != 0 {
			t.Errorf("the recreated project lists builds %v (total %d) for env %q; want none, they belong to the deleted project",
				buildIDs(builds), total, env)
		}
	}
	envs, err := f.builds.ListEnvsForProject(ctx, recreatedTenant, recreatedName)
	if err != nil {
		t.Fatalf("list build environments: %v", err)
	}
	if len(envs) != 0 {
		t.Errorf("the recreated project lists build environments %v; want none", envs)
	}
	previewWindow, err := f.builds.ListByProject(ctx, recreatedTenant, recreatedName, 20, 0)
	if err != nil {
		t.Fatalf("list builds by project: %v", err)
	}
	if len(previewWindow) != 0 {
		t.Errorf("ListByProject returns %v for the recreated project; want none", buildIDs(previewWindow))
	}
	summaries, err := f.projects.ListByTenantWithSummary(ctx, recreatedTenant)
	if err != nil {
		t.Fatalf("list project summaries: %v", err)
	}
	if len(summaries) != 1 {
		t.Fatalf("project summaries = %d; want the recreated project only", len(summaries))
	}
	if s := summaries[0]; s.LastDeployAt != nil || s.LatestBuildEnvironment != "" {
		t.Errorf("the recreated project's summary shows a last deploy (at %v, env %q, status %q); want none",
			s.LastDeployAt, s.LatestBuildEnvironment, s.LastDeployStatus)
	}
}

func TestRecreatedProjectListsOnlyItsOwnBuilds(t *testing.T) {
	f := newRecreatedProjectFixture(t)
	ctx := asTenant(recreatedTenant)
	deleted := f.createProject(t)
	f.submitBuild(t, "FAILED")
	f.deleteProject(t, deleted)

	// The deploy flow recreates the project itself (EnsureProject) when the
	// project was deleted and the user deploys again under the same name.
	own := f.submitBuild(t, "SUCCEEDED")

	builds, total, err := f.builds.ListByProjectAndEnv(ctx, recreatedTenant, recreatedName, "", 20, 0)
	if err != nil {
		t.Fatalf("list builds: %v", err)
	}
	if total != 1 || len(builds) != 1 || builds[0].ID != own {
		t.Errorf("the recreated project lists %v (total %d); want only its own build %s", buildIDs(builds), total, own)
	}
}

// Deleting the project detaches its builds; it does not erase them. The rows
// stay for the monthly build count the plan enforces (CountTenantBuildsSince)
// and for the release history that references them.
func TestDeletingAProjectKeepsItsBuildRows(t *testing.T) {
	f := newRecreatedProjectFixture(t)
	deleted := f.createProject(t)
	old := f.submitBuild(t, "FAILED")
	f.deleteProject(t, deleted)

	var kept int
	if err := f.seed.QueryRow(`SELECT count(*) FROM builds WHERE id = $1`, old).Scan(&kept); err != nil {
		t.Fatalf("count the deleted project's build: %v", err)
	}
	if kept != 1 {
		t.Errorf("the deleted project's build %s is gone; want the row kept for plan usage and release history", old)
	}
	// The plan-usage store runs on the request pool, as main wires it.
	n, err := store.NewPostgresPlanUsageStore(scopedRequestPool(t).Pool).BuildsThisMonth(context.Background(), recreatedTenant)
	if err != nil {
		t.Fatalf("count this month's builds: %v", err)
	}
	if n != 1 {
		t.Errorf("builds counted toward the plan this month = %d; want 1, deleting a project must not refund its builds", n)
	}
}
