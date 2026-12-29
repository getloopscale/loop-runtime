// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/lock"
	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/release"
	"github.com/getloopscale/loop-runtime/api/internal/release/releaseadapter"
	"github.com/getloopscale/loop-runtime/api/internal/release/rollbackhttp"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// Releases and rollbacks belong to the project that existed when they were
// made, not to whichever project carries the same name later. Both stored the
// project name only, so a project deleted and recreated under its old name
// listed the deleted project's rollbacks as its own, and a rollback of the new
// project could name a build or a release of the deleted one (#909). The same
// leak for builds was #908.
//
//	DATABASE_URL=<loop_runtime> LOOP_RUNTIME_API_DATABASE_URL=<loop_runtime_api> \
//	LOOP_RUNTIME_WORKER_DATABASE_URL=<loop_runtime_worker> \
//	  go test ./tests/integration/ -run RecreatedProject -v
const (
	releaseHistoryOwner   = "rrh-uid"
	releaseHistoryAccount = "acct-rrh"
	releaseHistoryTenant  = "tn-rrh-a"
	releaseHistoryOther   = "tn-rrh-b"
	releaseHistoryName    = "sample"
	releaseHistoryEnv     = "production"
)

// recordingRollbackDelivery stands in for the GitOps push and the sync, and
// keeps the id of every release whose manifests a rollback delivered.
type recordingRollbackDelivery struct {
	mu        sync.Mutex
	delivered []string
}

func (d *recordingRollbackDelivery) Activate(context.Context, deploycontracts.ActivationBuild, deploycontracts.BuildCallbackRequest) error {
	return nil
}

func (d *recordingRollbackDelivery) Rollback(_ context.Context, req deploycontracts.RollbackDeliveryRequest) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if req.TargetRelease != nil {
		d.delivered = append(d.delivered, req.TargetRelease.ID)
	}
	return nil
}

func (d *recordingRollbackDelivery) AwaitRollback(context.Context, deploycontracts.RollbackDeliveryRequest) error {
	return nil
}

func (d *recordingRollbackDelivery) RefuseRollback(context.Context, string, string, string) error {
	return nil
}

func (d *recordingRollbackDelivery) RollbackConverged(context.Context, deploycontracts.RollbackDeliveryRequest) (bool, error) {
	return true, nil
}

func (d *recordingRollbackDelivery) deliveredReleases() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.delivered...)
}

type releaseHistoryFixture struct {
	projects  *store.PostgresProjectStore
	builds    *store.BuildStoreSqlc
	releases  *store.ReleaseStoreSqlc
	rollbacks *store.RollbackStoreSqlc
	delivery  *recordingRollbackDelivery
	orch      *release.RollbackOrchestrator
	server    *httptest.Server
	seed      *sql.DB
	// pool is the tenant-scoped request pool: rollbacks are readable only there.
	pool *db.PgxAdapter
}

func newReleaseHistoryFixture(t *testing.T) *releaseHistoryFixture {
	t.Helper()
	_ = testPool(t) // skips when PostgreSQL is unreachable
	seed, err := sql.Open("pgx", seedDBURL())
	if err != nil {
		t.Fatalf("open seed DB: %v", err)
	}
	t.Cleanup(func() { _ = seed.Close() })
	cleanup := func() {
		for _, q := range []string{
			`DELETE FROM rollbacks WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM environment_targets WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM releases WHERE tenant_id IN ($1, $2)`,
			`DELETE FROM builds WHERE tenant_id IN ($1, $2)`,
		} {
			if _, err := seed.Exec(q, releaseHistoryTenant, releaseHistoryOther); err != nil {
				t.Errorf("cleanup %q: %v", q, err)
			}
		}
	}
	cleanup()
	projectCapSeed(t, seed, releaseHistoryOwner, releaseHistoryAccount, releaseHistoryTenant, releaseHistoryOther, "starter")
	t.Cleanup(func() { cleanup(); projectCapCleanup(t, seed, releaseHistoryOwner) })

	// Every store runs on the request pool, scoped to the caller, as main wires them.
	pool := tenantScopedRequestPool(t, 4)
	f := &releaseHistoryFixture{
		projects:  &store.PostgresProjectStore{DB: pool},
		builds:    store.NewBuildStoreSqlc(pool),
		releases:  store.NewReleaseStoreSqlc(pool),
		rollbacks: store.NewRollbackStoreSqlc(pool),
		delivery:  &recordingRollbackDelivery{},
		seed:      seed,
		pool:      pool,
	}
	f.orch = release.NewRollbackOrchestrator(release.RollbackOrchestratorDeps{
		Renderer:   fakeRollbackRenderer{},
		Releases:   f.releases,
		EnvTargets: store.NewPostgresEnvironmentTargetStore(pool, pool),
		Locker:     &lock.PoolEnvironmentLocker{Pool: pool.Pool},
		Delivery:   f.delivery,
		Log:        f.rollbacks,
		Logger:     slog.Default(),
	})
	t.Cleanup(f.orch.Wait)

	// The rollback endpoints as the router mounts them, with the adapters main wires.
	h := rollbackhttp.NewRollbackHandler(f.projects, &releaseadapter.RollbackServiceAdapter{Orchestrator: f.orch}, "").
		WithReleaseLookup(&releaseadapter.RollbackReleaseLookupAdapter{Store: f.releases}).
		WithHistory(&releaseadapter.RollbackHistoryAdapter{Store: f.rollbacks})
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			// Scoped to the caller's tenant, as scopeDatabaseToCaller scopes a request.
			ctx := context.WithValue(dbtx.WithTenantScope(req.Context(), releaseHistoryTenant), auth.UserContextKeyPublic(), &auth.UserContext{
				UserID: releaseHistoryOwner, TenantID: releaseHistoryTenant, Role: "owner",
			})
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	r.Post("/api/v1/projects/{name}/rollback", h.Create)
	r.Get("/api/v1/projects/{name}/rollbacks", h.List)
	f.server = httptest.NewServer(r)
	t.Cleanup(f.server.Close)
	return f
}

func (f *releaseHistoryFixture) createProject(t *testing.T) ports.ProjectResult {
	t.Helper()
	p, err := f.projects.CreateProject(asTenant(releaseHistoryTenant), ports.CreateProjectInput{
		TenantID: releaseHistoryTenant, Name: releaseHistoryName, CreatedBy: releaseHistoryOwner,
	})
	if err != nil {
		t.Fatalf("create project %s: %v", releaseHistoryName, err)
	}
	return p
}

// deploy submits a build the way the deploy flow does (the project row is
// ensured first), and creates its release in the given status, retiring the
// environment's active release first when the new one is ACTIVE.
func (f *releaseHistoryFixture) deploy(t *testing.T, status statemachine.ReleasePhase) (buildID, releaseID string) {
	t.Helper()
	ctx := asTenant(releaseHistoryTenant)
	if err := f.projects.EnsureProject(ctx, nil, releaseHistoryTenant, releaseHistoryName, releaseHistoryOwner); err != nil {
		t.Fatalf("ensure project: %v", err)
	}
	b := &db.Build{
		TenantID: releaseHistoryTenant, ProjectID: releaseHistoryName, Environment: releaseHistoryEnv,
		CreatedBy: releaseHistoryOwner, CorrelationID: "corr-rrh",
	}
	if err := f.builds.Create(ctx, nil, b); err != nil {
		t.Fatalf("create build: %v", err)
	}
	if _, err := f.seed.Exec(`UPDATE builds SET status = 'SUCCEEDED', finished_at = now() WHERE id = $1`, b.ID); err != nil {
		t.Fatalf("finish build %s: %v", b.ID, err)
	}
	if status == statemachine.RPhActive {
		if _, err := f.seed.Exec(`UPDATE releases SET status = 'SUPERSEDED'
			WHERE tenant_id = $1 AND project_id = $2 AND environment = $3 AND status = 'ACTIVE'`,
			releaseHistoryTenant, releaseHistoryName, releaseHistoryEnv); err != nil {
			t.Fatalf("supersede the active release: %v", err)
		}
	}
	rel := &db.Release{
		BuildID: b.ID, TenantID: releaseHistoryTenant, ProjectID: releaseHistoryName,
		Environment: releaseHistoryEnv, Status: string(status), CorrelationID: "corr-rrh",
		CreatedBy: releaseHistoryOwner, GitCommit: "gitops-" + b.ID, GitMirrorStatus: "mirrored",
	}
	if err := f.releases.Create(ctx, nil, rel); err != nil {
		t.Fatalf("create release of %s: %v", b.ID, err)
	}
	if status == statemachine.RPhActive {
		if _, err := f.seed.Exec(`INSERT INTO environment_targets
			(tenant_id, project_id, environment, desired_release_id, active_release_id, updated_by, correlation_id)
			VALUES ($1, $2, $3, $4, $4, $5, 'corr-rrh')
			ON CONFLICT (tenant_id, project_id, environment)
			DO UPDATE SET desired_release_id = $4, active_release_id = $4`,
			releaseHistoryTenant, releaseHistoryName, releaseHistoryEnv, rel.ID, releaseHistoryOwner); err != nil {
			t.Fatalf("point the environment at %s: %v", rel.ID, err)
		}
	}
	return b.ID, rel.ID
}

// deleteProject does what ProjectDeleter does to the database: it cancels the
// environment's releases and deletes the project row.
func (f *releaseHistoryFixture) deleteProject(t *testing.T, p ports.ProjectResult) {
	t.Helper()
	ctx := asTenant(releaseHistoryTenant)
	if _, err := f.releases.CancelAllByEnv(ctx, nil, releaseHistoryTenant, releaseHistoryName, releaseHistoryEnv); err != nil {
		t.Fatalf("cancel the releases of the deleted project: %v", err)
	}
	if err := f.projects.DeleteProject(ctx, releaseHistoryTenant, p.ID); err != nil {
		t.Fatalf("delete project: %v", err)
	}
}

func (f *releaseHistoryFixture) postRollback(t *testing.T, body map[string]string) (int, string) {
	t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("encode rollback request: %v", err)
	}
	resp, err := http.Post(f.server.URL+"/api/v1/projects/"+releaseHistoryName+"/rollback", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("POST rollback: %v", err)
	}
	defer resp.Body.Close()
	var out bytes.Buffer
	_, _ = out.ReadFrom(resp.Body)
	f.orch.Wait() // a started rollback settles after the answer
	return resp.StatusCode, out.String()
}

func (f *releaseHistoryFixture) listRollbacks(t *testing.T) []string {
	t.Helper()
	resp, err := http.Get(f.server.URL + "/api/v1/projects/" + releaseHistoryName + "/rollbacks")
	if err != nil {
		t.Fatalf("GET rollbacks: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET rollbacks = %d; want 200", resp.StatusCode)
	}
	var out struct {
		Rollbacks []struct {
			ID string `json:"id"`
		} `json:"rollbacks"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode rollbacks: %v", err)
	}
	ids := make([]string, 0, len(out.Rollbacks))
	for _, r := range out.Rollbacks {
		ids = append(ids, r.ID)
	}
	return ids
}

func (f *releaseHistoryFixture) releaseStatus(t *testing.T, id string) string {
	t.Helper()
	var status string
	if err := f.seed.QueryRow(`SELECT status FROM releases WHERE id = $1`, id).Scan(&status); err != nil {
		t.Fatalf("read the status of release %s: %v", id, err)
	}
	return status
}

func TestRecreatedProjectListsNoRollbacksOfTheDeletedProject(t *testing.T) {
	f := newReleaseHistoryFixture(t)
	deleted := f.createProject(t)
	f.deploy(t, statemachine.RPhActive)
	f.deploy(t, statemachine.RPhActive)
	if code, body := f.postRollback(t, map[string]string{"environment": releaseHistoryEnv}); code != http.StatusAccepted {
		t.Fatalf("rollback of the first project = %d %s; want 202", code, body)
	}
	before := f.listRollbacks(t)
	if len(before) != 1 {
		t.Fatalf("the first project lists rollbacks %v; want the one it made", before)
	}
	f.deleteProject(t, deleted)

	f.createProject(t)

	if got := f.listRollbacks(t); len(got) != 0 {
		t.Errorf("the recreated project lists rollbacks %v; want none, they belong to the deleted project", got)
	}
	// Detached, not erased: the row stays as the record of what happened.
	var kept int
	if err := f.pool.QueryRow(asTenant(releaseHistoryTenant), `SELECT count(*) FROM rollbacks WHERE id = $1`, before[0]).Scan(&kept); err != nil {
		t.Fatalf("count the deleted project's rollback: %v", err)
	}
	if kept != 1 {
		t.Errorf("the deleted project's rollback %s is gone; want the row kept", before[0])
	}
}

// A rollback of the recreated project must never deliver a release of the
// deleted one, whether the caller names its build or the release itself.
func TestRecreatedProjectCannotRollBackToTheDeletedProjectsRelease(t *testing.T) {
	for _, tc := range []struct {
		name string
		body func(oldBuild, oldRelease string) map[string]string
	}{
		{"by build id", func(oldBuild, _ string) map[string]string {
			return map[string]string{"environment": releaseHistoryEnv, "build_id": oldBuild}
		}},
		{"by release id", func(_, oldRelease string) map[string]string {
			return map[string]string{"environment": releaseHistoryEnv, "to_release_id": oldRelease}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReleaseHistoryFixture(t)
			deleted := f.createProject(t)
			oldBuild, oldRelease := f.deploy(t, statemachine.RPhSuperseded)
			f.deploy(t, statemachine.RPhActive)
			f.deleteProject(t, deleted)

			// The deploy flow recreates the project itself (EnsureProject).
			_, current := f.deploy(t, statemachine.RPhActive)

			code, body := f.postRollback(t, tc.body(oldBuild, oldRelease))

			if code == http.StatusAccepted {
				t.Errorf("rollback to the deleted project's release %s = 202 %s; want it refused", oldRelease, body)
			}
			if got := f.delivery.deliveredReleases(); len(got) != 0 {
				t.Errorf("the rollback delivered the manifests of releases %v; want none, %s belongs to the deleted project", got, oldRelease)
			}
			if st := f.releaseStatus(t, current); st != string(statemachine.RPhActive) {
				t.Errorf("the recreated project's release %s is %s after the refused rollback; want ACTIVE", current, st)
			}
			if st := f.releaseStatus(t, oldRelease); st != string(statemachine.RPhCancelled) {
				t.Errorf("the deleted project's release %s is %s; want it left CANCELLED", oldRelease, st)
			}
		})
	}
}

// The release lookups by environment (the rollback lookup, the convergence
// loop, the scaler, the domain provisioner) see only the releases of the
// project that has the name now.
func TestRecreatedProjectReleaseLookupsSeeOnlyItsOwnReleases(t *testing.T) {
	f := newReleaseHistoryFixture(t)
	deleted := f.createProject(t)
	f.deploy(t, statemachine.RPhActive)
	f.deleteProject(t, deleted)
	_, own := f.deploy(t, statemachine.RPhActive)

	got, err := f.releases.ListByEnv(asTenant(releaseHistoryTenant), releaseHistoryTenant, releaseHistoryName, releaseHistoryEnv, 50)
	if err != nil {
		t.Fatalf("list releases: %v", err)
	}
	if len(got) != 1 || got[0].ID != own {
		ids := make([]string, 0, len(got))
		for _, r := range got {
			ids = append(ids, r.ID)
		}
		t.Errorf("the recreated project's environment lists releases %v; want only its own %s", ids, own)
	}
}
