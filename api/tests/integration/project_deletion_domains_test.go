// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/domains"
	"github.com/getloopscale/loop-runtime/api/internal/lock"
	"github.com/getloopscale/loop-runtime/api/internal/projects"
)

// noGitOps is a tenant GitOps repository with nothing in it.
type noGitOps struct{}

func (noGitOps) Push(context.Context, deploycontracts.GitOpsPushOpts) (string, error) { return "", nil }
func (noGitOps) Remove(context.Context, deploycontracts.GitOpsRemoveOpts) (string, error) {
	return "", nil
}

// A deleted project leaves no custom domain behind. The edge routes every active custom
// domain to its tenant's cell (ListActiveHosts, setup_edge_route.go), so a domain of a
// deleted project would keep being routed, and would hold its name from any other tenant
// (#2001). The deletion hands the domains to the domain provisioner and waits for it: the
// edge stops routing them at the first attempt, and the rows are gone once the provisioner
// ran, as it does in production on the commit's notification.
func TestProjectDeletionRemovesTheProjectsCustomDomains(t *testing.T) {
	f := newProjectDeletionFixture(t)
	ctx := asTenant(pdTenant)
	p := f.createProject(t, pdTenant, "pd-domains")
	kept := f.createProject(t, pdTenant, "pd-domains-kept")
	const deleted, other = "app.pd-domains.example.org", "app.pd-domains-kept.example.org"
	for _, d := range []struct{ project, domain string }{{p.Name, deleted}, {kept.Name, other}} {
		if _, err := f.seed.Exec(`INSERT INTO custom_domains
			(id, tenant_id, project_name, app_name, environment, domain, status, verification_token)
			VALUES ('dom-' || $3, $1, $2, 'api', 'production', $3, 'active', 'token')`, pdTenant, d.project, d.domain); err != nil {
			t.Fatalf("register %s: %v", d.domain, err)
		}
	}
	t.Cleanup(func() {
		if _, err := f.seed.Exec(`DELETE FROM custom_domains WHERE tenant_id = $1`, pdTenant); err != nil {
			t.Errorf("cleanup custom_domains: %v", err)
		}
	})
	pool := scopedRequestPool(t)
	locker := &lock.PoolEnvironmentLocker{Pool: testPool(t)}
	// The stores production gives them (main.go): the deleter runs under the deletion's tenant
	// on the request pool, the provisioner sweeps every tenant on the background pool.
	domainStore := &store.PostgresDomainStore{DB: pool}
	worker := &db.PgxAdapter{Pool: workerPool(t)}
	deleter := projects.NewProjectDeleter(projects.ProjectDeleterDeps{
		BuildStore:     f.builds,
		EnvTargetStore: store.NewPostgresEnvironmentTargetStore(pool, pool),
		ReleaseStore:   store.NewReleaseStoreSqlc(pool),
		ProjectStore:   f.projects,
		Locker:         locker,
		GitOps:         noGitOps{},
		Domains:        domainStore,
	})
	in := projects.ProjectDeleteInput{
		TenantID: pdTenant, ProjectID: p.ID, ProjectName: p.Name, Environments: []string{"production"},
		DeletedBy: pdOwner, CorrelationID: "corr-pd",
	}
	if _, err := deleter.Delete(ctx, in); !errors.Is(err, projects.ErrDeletionWaiting) {
		t.Fatalf("the first attempt to delete %s returned %v, want it to wait for the domain provisioner", p.Name, err)
	}

	hosts, err := (&store.PostgresDomainStore{DB: worker}).ListActiveHosts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	routed := map[string]bool{}
	for _, h := range hosts {
		routed[h.Domain] = true
	}
	if routed[deleted] {
		t.Errorf("the edge still routes %s, a custom domain of the deleted project %s", deleted, p.Name)
	}
	if !routed[other] {
		t.Errorf("the edge no longer routes %s, a custom domain of project %s, which was not deleted", other, kept.Name)
	}
	provisioner := domains.NewDomainProvisioner(&store.PostgresDomainStore{DB: worker}, store.NewReleaseStoreSqlc(worker),
		store.NewBuildStoreSqlc(worker), noGitOps{}, locker,
		slog.Default(), domains.DefaultDomainProvisionerConfig())
	provisioner.ProcessOnce(context.Background())
	if _, err := deleter.Delete(ctx, in); err != nil {
		t.Fatalf("delete project %s after the provisioner ran: %v", p.Name, err)
	}

	var left int
	if err := f.seed.QueryRow(`SELECT count(*) FROM custom_domains WHERE tenant_id = $1 AND project_name = $2`, pdTenant, p.Name).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Errorf("%d custom domains of the deleted project %s are still registered", left, p.Name)
	}
	var status string
	if err := f.seed.QueryRow(`SELECT status FROM custom_domains WHERE domain = $1`, other).Scan(&status); err != nil || status != "active" {
		t.Errorf("the domain %s of project %s, which was not deleted, is %q (%v), want active", other, kept.Name, status, err)
	}
}
