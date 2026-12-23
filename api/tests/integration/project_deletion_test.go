// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"database/sql"
	"sort"
	"sync"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// Project deletion runs off the request (#1011), and the tenant image repositories of a
// deleted project are deleted (#1018). These tests hold the SQL of migration 000088 to the
// behaviour the worker and the registry loop rely on.
//
//	DATABASE_URL=<loop_runtime_api> LOOP_RUNTIME_WORKER_DATABASE_URL=<loop_runtime_worker> \
//	  go test ./tests/integration/ -run ProjectDeletion -v
const (
	pdOwner   = "pd-uid"
	pdAccount = "acct-pd"
	pdTenant  = "tn-pd-a"
	pdOther   = "tn-pd-b"
)

type projectDeletionFixture struct {
	deletions *store.PostgresProjectDeletionStore // request pool, tenant scoped
	worker    *store.PostgresProjectDeletionStore // cross-tenant pool
	queue     *store.PostgresRegistryRepositoryQueue
	projects  *store.PostgresProjectStore
	builds    *store.BuildStoreSqlc
	seed      *sql.DB
}

func newProjectDeletionFixture(t *testing.T) projectDeletionFixture {
	t.Helper()
	_ = testPool(t) // skips when PostgreSQL is unreachable
	seed, err := sql.Open("pgx", seedDBURL())
	if err != nil {
		t.Fatalf("open seed DB: %v", err)
	}
	t.Cleanup(func() { _ = seed.Close() })
	cleanup := func() {
		for _, q := range []string{
			`DELETE FROM registry_repository_deletions WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM project_deletions WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM builds WHERE tenant_id IN ($1, $2)`,
		} {
			if _, err := seed.Exec(q, pdTenant, pdOther); err != nil {
				t.Errorf("cleanup %q: %v", q, err)
			}
		}
	}
	cleanup()
	projectCapSeed(t, seed, pdOwner, pdAccount, pdTenant, pdOther, "pro")
	t.Cleanup(func() { cleanup(); projectCapCleanup(t, seed, pdOwner) })
	workerDB := &db.PgxAdapter{Pool: workerPool(t)}
	return projectDeletionFixture{
		deletions: &store.PostgresProjectDeletionStore{DB: scopedRequestPool(t)},
		worker:    &store.PostgresProjectDeletionStore{DB: workerDB},
		queue:     &store.PostgresRegistryRepositoryQueue{DB: workerDB},
		projects:  &store.PostgresProjectStore{DB: scopedRequestPool(t)},
		builds:    store.NewBuildStoreSqlc(scopedRequestPool(t)),
		seed:      seed,
	}
}

func (f projectDeletionFixture) createProject(t *testing.T, tenant, name string) ports.ProjectResult {
	t.Helper()
	p, err := f.projects.CreateProject(asTenant(tenant), ports.CreateProjectInput{TenantID: tenant, Name: name, CreatedBy: pdOwner})
	if err != nil {
		t.Fatalf("create project %s: %v", name, err)
	}
	return p
}

// pushBuild records a build of the project that pushed an image for each app, aged by age.
func (f projectDeletionFixture) pushBuild(t *testing.T, tenant, project string, age time.Duration, apps ...string) {
	t.Helper()
	ctx := asTenant(tenant)
	if err := f.projects.EnsureProject(ctx, nil, tenant, project, pdOwner); err != nil {
		t.Fatalf("ensure project: %v", err)
	}
	b := &db.Build{TenantID: tenant, ProjectID: project, Environment: "production", CreatedBy: pdOwner, CorrelationID: "corr-pd"}
	if err := f.builds.Create(ctx, nil, b); err != nil {
		t.Fatalf("create build: %v", err)
	}
	if _, err := f.seed.Exec(`UPDATE builds SET status = 'SUCCEEDED', finished_at = now(), created_at = now() - make_interval(secs => $2) WHERE id = $1`,
		b.ID, age.Seconds()); err != nil {
		t.Fatalf("finish build: %v", err)
	}
	// The apps are recorded the way a deploy records them (SetAppsSpec at submission), not
	// as rows nothing in the API writes: the repositories a deletion finds must come from
	// what a real build leaves behind.
	specs := make([]db.BuildAppSpec, 0, len(apps))
	for _, app := range apps {
		specs = append(specs, db.BuildAppSpec{Name: app, Type: "server", Port: 3000})
	}
	if err := f.builds.SetAppsSpec(ctx, nil, b.ID, specs); err != nil {
		t.Fatalf("record the apps of the build: %v", err)
	}
}

func (f projectDeletionFixture) deleteProjectRow(t *testing.T, tenant, project string) {
	t.Helper()
	p, err := f.projects.GetByName(asTenant(tenant), tenant, project)
	if err != nil || p == nil {
		t.Fatalf("get project %s: %v, %v", project, p, err)
	}
	if err := f.projects.DeleteProject(asTenant(tenant), tenant, p.ID); err != nil {
		t.Fatalf("delete project %s: %v", project, err)
	}
}

func request(p ports.ProjectResult, environment string) ports.ProjectDeletionRequest {
	return ports.ProjectDeletionRequest{
		TenantID: pdTenant, ProjectID: p.ID, ProjectName: p.Name, Environment: environment,
		Environments: []string{"production"}, RequestedBy: pdOwner, CorrelationID: "corr-pd",
	}
}

// A repeated DELETE answers with the operation already running, also when the two requests
// race.
func TestProjectDeletionRepeatedRequestReturnsTheSameOperation(t *testing.T) {
	f := newProjectDeletionFixture(t)
	p := f.createProject(t, pdTenant, "web")
	ctx := asTenant(pdTenant)

	first, err := f.deletions.Request(ctx, request(p, ""))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	ids := make([]string, 8)
	errs := make([]error, 8)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d, err := f.deletions.Request(ctx, request(p, ""))
			ids[i], errs[i] = d.ID, err
		}()
	}
	wg.Wait()

	for i := range ids {
		if errs[i] != nil || ids[i] != first.ID {
			t.Errorf("request %d answered %q (%v), want the running operation %s", i, ids[i], errs[i], first.ID)
		}
	}
	if first.State != ports.ProjectDeletionDeleting || len(first.Environments) != 1 {
		t.Errorf("new operation %+v: want state deleting with its environments", first)
	}
	other, err := f.deletions.Request(ctx, request(p, "preview"))
	if err != nil || other.ID == first.ID {
		t.Errorf("deleting one environment answered %q (%v): want an operation of its own", other.ID, err)
	}
}

// Once a deletion finished, the status URL still answers, and a new request starts a new
// operation.
func TestProjectDeletionCompletedOperationStaysReadable(t *testing.T) {
	f := newProjectDeletionFixture(t)
	p := f.createProject(t, pdTenant, "web")
	ctx := asTenant(pdTenant)
	d, err := f.deletions.Request(ctx, request(p, ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.worker.Complete(context.Background(), d); err != nil {
		t.Fatal(err)
	}

	got, err := f.deletions.Get(ctx, pdTenant, d.ID)
	if err != nil || got == nil || got.State != ports.ProjectDeletionDeleted || got.CompletedAt == nil {
		t.Fatalf("completed operation reads %+v (%v): want deleted with completed_at", got, err)
	}
	again, err := f.deletions.Request(ctx, request(p, ""))
	if err != nil || again.ID == d.ID {
		t.Errorf("a request after completion answered %q (%v): want a new operation", again.ID, err)
	}
	if active, err := f.deletions.ActiveFor(ctx, pdTenant, "web", "production"); err != nil || active == nil || active.ID != again.ID {
		t.Errorf("active deletion for web/production = %+v (%v): want %s", active, err, again.ID)
	}
}

// Another team sees neither the operation nor its status.
func TestProjectDeletionIsTenantScoped(t *testing.T) {
	f := newProjectDeletionFixture(t)
	p := f.createProject(t, pdTenant, "web")
	d, err := f.deletions.Request(asTenant(pdTenant), request(p, ""))
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.deletions.Get(asTenant(pdOther), pdOther, d.ID)
	if err != nil || got != nil {
		t.Errorf("the other team reads %+v (%v): want nothing", got, err)
	}
	got, err = f.deletions.Get(asTenant(pdOther), pdTenant, d.ID)
	if err != nil || got != nil {
		t.Errorf("the other team naming the owner reads %+v (%v): want nothing", got, err)
	}
}

// The worker claims a due operation once; a deferred one waits for its next attempt.
func TestProjectDeletionClaimLeaseAndDefer(t *testing.T) {
	f := newProjectDeletionFixture(t)
	p := f.createProject(t, pdTenant, "web")
	d, err := f.deletions.Request(asTenant(pdTenant), request(p, ""))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	claimed := claimOurs(t, f, ctx)
	if len(claimed) != 1 || claimed[0].ID != d.ID || claimed[0].Attempts != 1 {
		t.Fatalf("first claim %+v: want the operation, attempt 1", claimed)
	}
	if again := claimOurs(t, f, ctx); len(again) != 0 {
		t.Fatalf("a held operation was claimed again: %+v", again)
	}
	if err := f.worker.Defer(ctx, claimed[0], time.Now().Add(time.Hour), "cell-1 did not answer"); err != nil {
		t.Fatal(err)
	}
	if again := claimOurs(t, f, ctx); len(again) != 0 {
		t.Fatalf("a deferred operation was claimed before its time: %+v", again)
	}
	got, _ := f.deletions.Get(asTenant(pdTenant), pdTenant, d.ID)
	if got == nil || got.LastError != "cell-1 did not answer" || got.State != ports.ProjectDeletionDeleting {
		t.Fatalf("deferred operation reads %+v: want deleting with the error", got)
	}
	if _, err := f.seed.Exec(`UPDATE project_deletions SET next_attempt_at = now() WHERE id = $1`, d.ID); err != nil {
		t.Fatal(err)
	}
	if again := claimOurs(t, f, ctx); len(again) != 1 || again[0].Attempts != 2 {
		t.Fatalf("a due operation after its defer: %+v, want attempt 2", again)
	}
}

func claimOurs(t *testing.T, f projectDeletionFixture, ctx context.Context) []ports.ProjectDeletion {
	t.Helper()
	all, err := f.worker.ClaimDue(ctx, 100, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var ours []ports.ProjectDeletion
	for _, d := range all {
		if d.TenantID == pdTenant || d.TenantID == pdOther {
			ours = append(ours, d)
		}
	}
	return ours
}

// A project's repositories are the ones its builds pushed to, less one a live project of
// the same team shares: "web" with app "api-x" and "web-api" with app "x".
func TestProjectDeletionRepositoriesSkipOnesALiveProjectShares(t *testing.T) {
	f := newProjectDeletionFixture(t)
	web := f.createProject(t, pdTenant, "web")
	f.pushBuild(t, pdTenant, "web", 0, "api-x", "front")
	f.pushBuild(t, pdTenant, "web-api", 0, "x")
	f.pushBuild(t, pdOther, "web", 0, "front")

	got, err := f.deletions.ProjectRegistryRepositories(asTenant(pdTenant), pdTenant, "web", web.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{pdTenant + "/web-front"}; !equalStrings(got, want) {
		t.Errorf("repositories of web = %v, want %v", got, want)
	}
}

// The sweep takes only repositories whose project the database confirms deleted, and not
// one it already deleted after the last push.
func TestProjectDeletionSweepTakesOnlyDeletedProjects(t *testing.T) {
	f := newProjectDeletionFixture(t)
	f.pushBuild(t, pdTenant, "gone", 2*time.Hour, "app")
	f.pushBuild(t, pdTenant, "fresh-gone", 0, "app")
	f.pushBuild(t, pdTenant, "live", 2*time.Hour, "app")
	f.deleteProjectRow(t, pdTenant, "gone")
	f.deleteProjectRow(t, pdTenant, "fresh-gone")
	ctx := context.Background()

	got := sweepOurs(t, f, ctx)
	if want := []string{pdTenant + "/gone-app"}; !equalStrings(got, want) {
		t.Fatalf("sweep candidates = %v, want %v (a live project and a recent push stay)", got, want)
	}

	if err := f.queue.Queue(ctx, ports.QueuedRegistryRepository{RepositoryPath: pdTenant + "/gone-app", TenantID: pdTenant, ProjectName: "gone"}, ports.RegistryDeletionSweep); err != nil {
		t.Fatal(err)
	}
	if got := sweepOurs(t, f, ctx); len(got) != 0 {
		t.Fatalf("a queued repository is a candidate again: %v", got)
	}
	if err := f.queue.MarkDeleted(ctx, ports.QueuedRegistryRepository{RepositoryPath: pdTenant + "/gone-app", TenantID: pdTenant}); err != nil {
		t.Fatal(err)
	}
	if got := sweepOurs(t, f, ctx); len(got) != 0 {
		t.Fatalf("a repository deleted after its last push is a candidate again: %v", got)
	}

	// A project of the same name, created and deleted again, pushed after that delete.
	f.pushBuild(t, pdTenant, "gone", 90*time.Minute, "app")
	f.deleteProjectRow(t, pdTenant, "gone")
	if _, err := f.seed.Exec(`UPDATE registry_repository_deletions SET deleted_at = now() - interval '2 hours' WHERE repository_path = $1`, pdTenant+"/gone-app"); err != nil {
		t.Fatal(err)
	}
	if got := sweepOurs(t, f, ctx); !equalStrings(got, []string{pdTenant + "/gone-app"}) {
		t.Fatalf("a repository pushed to after its delete: candidates %v, want it again", got)
	}
}

func sweepOurs(t *testing.T, f projectDeletionFixture, ctx context.Context) []string {
	t.Helper()
	all, err := f.queue.SweepCandidates(ctx, time.Hour, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var ours []string
	for _, c := range all {
		if c.TenantID == pdTenant || c.TenantID == pdOther {
			ours = append(ours, c.RepositoryPath)
		}
	}
	sort.Strings(ours)
	return ours
}

// The registry loop drains due rows once, leaves a live project's repository alone, and a
// row it deleted stays as the record that stops the sweep.
func TestProjectDeletionRegistryQueueDrain(t *testing.T) {
	f := newProjectDeletionFixture(t)
	f.pushBuild(t, pdTenant, "live", 0, "app")
	ctx := context.Background()
	for _, r := range []ports.QueuedRegistryRepository{
		{RepositoryPath: pdTenant + "/gone-app", TenantID: pdTenant, ProjectName: "gone"},
		{RepositoryPath: pdTenant + "/live-app", TenantID: pdTenant, ProjectName: "live"},
	} {
		if err := f.queue.Queue(ctx, r, ports.RegistryDeletionTeam); err != nil {
			t.Fatal(err)
		}
	}

	claimed := claimQueueOurs(t, f, ctx)
	if len(claimed) != 2 {
		t.Fatalf("claimed %+v, want both rows", claimed)
	}
	if again := claimQueueOurs(t, f, ctx); len(again) != 0 {
		t.Fatalf("held rows were claimed again: %+v", again)
	}
	for _, r := range claimed {
		inUse, err := f.queue.InUse(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		if inUse != (r.ProjectName == "live") {
			t.Errorf("%s in use = %v", r.RepositoryPath, inUse)
		}
	}
}

func claimQueueOurs(t *testing.T, f projectDeletionFixture, ctx context.Context) []ports.QueuedRegistryRepository {
	t.Helper()
	all, err := f.queue.ClaimDue(ctx, 100, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var ours []ports.QueuedRegistryRepository
	for _, r := range all {
		if r.TenantID == pdTenant || r.TenantID == pdOther {
			ours = append(ours, r)
		}
	}
	return ours
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// A deploy is refused while the project, or the environment it targets, is being deleted;
// another environment's deploy goes on. The list shows the running deletions only.
func TestProjectDeletionHoldsDeploysToWhatItDeletes(t *testing.T) {
	f := newProjectDeletionFixture(t)
	p := f.createProject(t, pdTenant, "web")
	ctx := asTenant(pdTenant)
	preview, err := f.deletions.Request(ctx, request(p, "preview"))
	if err != nil {
		t.Fatal(err)
	}

	for env, want := range map[string]bool{"preview": true, "production": false} {
		if got, err := f.deletions.ProjectBeingDeleted(ctx, pdTenant, "web", env); err != nil || got != want {
			t.Errorf("deploy to %s held = %v (%v), want %v", env, got, err, want)
		}
	}
	if got, err := f.deletions.ProjectBeingDeleted(asTenant(pdOther), pdOther, "web", "preview"); err != nil || got {
		t.Errorf("another team's web/preview held = %v (%v)", got, err)
	}

	if _, err := f.deletions.Request(ctx, request(p, "")); err != nil {
		t.Fatal(err)
	}
	if got, err := f.deletions.ProjectBeingDeleted(ctx, pdTenant, "web", "production"); err != nil || !got {
		t.Errorf("deploy to production during the whole project's deletion held = %v (%v)", got, err)
	}
	if err := f.worker.Complete(context.Background(), preview); err != nil {
		t.Fatal(err)
	}
	active, err := f.deletions.ListActive(ctx, pdTenant)
	if err != nil || len(active) != 1 || active[0].Environment != "" {
		t.Errorf("running deletions %+v (%v): want only the whole project's", active, err)
	}
}

// A succeeded build of the project that names no app pushed to a repository no path names;
// the deletion counts it and refuses before deleting anything (#1018). A build of a deleted
// project of the same name does not count: that deletion is over. Nor does one of another
// project or another team.
func TestProjectDeletionCountsOnlyTheProjectsOwnBuildsThatNameNoApp(t *testing.T) {
	f := newProjectDeletionFixture(t)
	f.pushBuild(t, pdTenant, "web", 0) // a deleted predecessor's build
	f.deleteProjectRow(t, pdTenant, "web")
	web := f.createProject(t, pdTenant, "web")
	f.pushBuild(t, pdTenant, "web", 0, "front")
	f.pushBuild(t, pdTenant, "web-api", 0)
	f.pushBuild(t, pdOther, "web", 0)

	got, err := f.deletions.ProjectBuildsWithoutApps(asTenant(pdTenant), pdTenant, "web", web.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got != 0 {
		t.Errorf("builds of web that push where no path names = %d, want 0 (the predecessor's does not count)", got)
	}

	f.pushBuild(t, pdTenant, "web", 0)
	if got, err = f.deletions.ProjectBuildsWithoutApps(asTenant(pdTenant), pdTenant, "web", web.ID); err != nil || got != 1 {
		t.Errorf("after a build of web that names no app: %d, %v; want 1", got, err)
	}
}

// A GitHub descriptor's app name is not checked (#1228). A name no app can have, such as
// "backend/api", yields no repository path, which the registry deleter would refuse on every
// attempt, and its succeeded build counts as one the deletion cannot name.
func TestProjectDeletionNamesNoRepositoryFromAnInvalidAppName(t *testing.T) {
	f := newProjectDeletionFixture(t)
	web := f.createProject(t, pdTenant, "web")
	f.pushBuild(t, pdTenant, "web", 0, "front", "backend/api")

	repositories, err := f.deletions.ProjectRegistryRepositories(asTenant(pdTenant), pdTenant, "web", web.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{pdTenant + "/web-front"}; !equalStrings(repositories, want) {
		t.Errorf("repositories of web = %v, want %v", repositories, want)
	}
	got, err := f.deletions.ProjectBuildsWithoutApps(asTenant(pdTenant), pdTenant, "web", web.ID)
	if err != nil || got != 1 {
		t.Errorf("builds of web with an invalid app name = %d, %v; want 1", got, err)
	}
}

// build_apps is gone: nothing wrote it, and the deletion that read it deleted no repository
// (#1018). 000100's rollback brings back the empty table as 000099 left it, the worker's
// grant included, and its up drops it again.
func TestProjectDeletionBuildAppsMigrationRoundTrip(t *testing.T) {
	admin := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	ctx := context.Background()
	tx, err := admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	exists := func() bool {
		t.Helper()
		var present bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass('public.build_apps') IS NOT NULL`).Scan(&present); err != nil {
			t.Fatal(err)
		}
		return present
	}
	if exists() {
		t.Fatal("build_apps exists after the migrations; 000100 drops it")
	}

	if _, err := tx.Exec(ctx, migrationStatements(t, "000100_drop_build_apps.down.sql")); err != nil {
		t.Fatalf("roll back 000100: %v", err)
	}
	if !exists() {
		t.Fatal("000100's rollback did not bring build_apps back")
	}
	var cascade, unique, index, workerGrant bool
	if err := tx.QueryRow(ctx, `SELECT
	    EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'build_apps_build_id_fkey' AND confdeltype = 'c'),
	    EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'build_apps_build_id_app_name_key' AND contype = 'u'),
	    EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = 'idx_build_apps_build_id'),
	    NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_worker')
	      OR has_table_privilege('loop_runtime_worker', 'build_apps', 'SELECT, INSERT, UPDATE, DELETE')`).
		Scan(&cascade, &unique, &index, &workerGrant); err != nil {
		t.Fatal(err)
	}
	if !cascade || !unique || !index || !workerGrant {
		t.Fatalf("restored build_apps: cascade from builds %v, unique (build_id, app_name) %v, index %v, worker grant %v",
			cascade, unique, index, workerGrant)
	}

	if _, err := tx.Exec(ctx, migrationStatements(t, "000100_drop_build_apps.up.sql")); err != nil {
		t.Fatalf("apply 000100 again: %v", err)
	}
	if exists() {
		t.Fatal("000100 did not drop build_apps")
	}
}
