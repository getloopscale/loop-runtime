// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projects_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/projects"
)

// fakeDomains is the custom_domains table as the deletion reads and writes it: a list
// filtered by project and environment, read in pages, and a compare-and-set status move that
// fails when the domain is no longer in the status read, as the store's does.
type fakeDomains struct {
	rows          []ports.CustomDomain
	transitionErr error
}

func (f *fakeDomains) ListByTenant(_ context.Context, tenantID string, filter ports.DomainListFilter) ([]ports.CustomDomain, int, error) {
	var matched []ports.CustomDomain
	for _, d := range f.rows {
		if d.TenantID != tenantID || (filter.Project != "" && d.ProjectName != filter.Project) ||
			(filter.Environment != "" && d.Environment != filter.Environment) {
			continue
		}
		matched = append(matched, d)
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	from := min(filter.Offset, len(matched))
	to := min(from+limit, len(matched))
	return matched[from:to], len(matched), nil
}

func (f *fakeDomains) TransitionStatus(_ context.Context, domain, expected, next string) error {
	if f.transitionErr != nil {
		return f.transitionErr
	}
	for i := range f.rows {
		if f.rows[i].Domain == domain && f.rows[i].Status == expected {
			f.rows[i].Status = next
			return nil
		}
	}
	return fmt.Errorf("domain %s not in expected status %s", domain, expected)
}

// provisionerRuns is the domain provisioner's removal: every row in removing is deleted.
func (f *fakeDomains) provisionerRuns() {
	kept := f.rows[:0]
	for _, d := range f.rows {
		if d.Status != "removing" {
			kept = append(kept, d)
		}
	}
	f.rows = kept
}

func (f *fakeDomains) status(domain string) string {
	for _, d := range f.rows {
		if d.Domain == domain {
			return d.Status
		}
	}
	return "gone"
}

func domainOf(project, env, name, status string) ports.CustomDomain {
	return ports.CustomDomain{ID: "id-" + name, Domain: name, TenantID: "tn-1", ProjectName: project,
		AppName: "api", Environment: env, Status: status}
}

func domainsDeleter(log *stepLog, domains *fakeDomains, projectStore *fakeDeleteProjectStore) *projects.ProjectDeleter {
	return projects.NewProjectDeleter(projects.ProjectDeleterDeps{
		BuildStore:     newFakeDeleteBuildStore(),
		EnvTargetStore: newFakeDeleteEnvTargetStore(),
		ProjectStore:   projectStore,
		Locker:         &fakeDeleteLocker{},
		GitOps:         loggedGitOps{log},
		Environments:   loggedEnvironments{log},
		Domains:        domains,
	})
}

// A deleted project's custom domains go through the provisioner's removal, which takes away
// their routes, certificates and zones, and the deletion goes on only once none is left: the
// edge stops routing them at the first attempt, and the names are free again at the end.
func TestProjectDeletionHandsItsCustomDomainsToTheProvisionerAndWaits(t *testing.T) {
	domains := &fakeDomains{rows: []ports.CustomDomain{
		domainOf("web", "production", "app.web.example.org", "active"),
		domainOf("web", "preview", "preview.web.example.org", "verified"),
		domainOf("web", "production", "old.web.example.org", "removing"),
		domainOf("other", "production", "app.other.example.org", "active"),
	}}
	log := &stepLog{}
	projectStore := &fakeDeleteProjectStore{}
	deleter := domainsDeleter(log, domains, projectStore)
	var steps []string
	in := projects.ProjectDeleteInput{
		TenantID: "tn-1", ProjectID: "p-1", ProjectName: "web",
		Progress: func(step string) { steps = append(steps, step) },
	}

	_, err := deleter.Delete(context.Background(), in)

	if !errors.Is(err, projects.ErrDeletionWaiting) {
		t.Fatalf("the first attempt returned %v, want it to wait for the provisioner", err)
	}
	for _, name := range []string{"app.web.example.org", "preview.web.example.org", "old.web.example.org"} {
		if got := domains.status(name); got != "removing" {
			t.Errorf("%s of the deleted project is %s, want removing", name, got)
		}
	}
	if got := domains.status("app.other.example.org"); got != "active" {
		t.Errorf("the domain of another project is %s, want active", got)
	}
	if len(log.calls) != 0 || projectStore.deleted {
		t.Errorf("the attempt went past the domains while 3 were left: steps %v, project row deleted %v", log.calls, projectStore.deleted)
	}
	if got := strings.Join(steps, ","); got != "stop_deploys,custom_domains" {
		t.Errorf("steps reported %s, want stop_deploys,custom_domains", got)
	}

	domains.provisionerRuns()
	if _, err := deleter.Delete(context.Background(), in); err != nil {
		t.Fatalf("the attempt after the provisioner removed the domains: %v", err)
	}

	if !projectStore.deleted {
		t.Error("the project row is still there once its domains are gone")
	}
	if got := domains.status("app.other.example.org"); got != "active" {
		t.Errorf("the domain of another project is %s, want active", got)
	}
}

// The deletion of one environment removes that environment's domains and no other.
func TestEnvironmentDeletionRemovesOnlyItsCustomDomains(t *testing.T) {
	domains := &fakeDomains{rows: []ports.CustomDomain{
		domainOf("web", "production", "app.web.example.org", "active"),
		domainOf("web", "preview", "preview.web.example.org", "active"),
	}}
	deleter := domainsDeleter(&stepLog{}, domains, &fakeDeleteProjectStore{})

	_, err := deleter.Delete(context.Background(), projects.ProjectDeleteInput{
		TenantID: "tn-1", ProjectID: "p-1", ProjectName: "web", Environment: "preview",
	})

	if !errors.Is(err, projects.ErrDeletionWaiting) {
		t.Fatalf("the attempt returned %v, want it to wait for the provisioner", err)
	}
	if got := domains.status("preview.web.example.org"); got != "removing" {
		t.Errorf("the deleted environment's domain is %s, want removing", got)
	}
	if got := domains.status("app.web.example.org"); got != "active" {
		t.Errorf("the production domain is %s after deleting preview, want active", got)
	}
}

// Every domain is handed over in one attempt, however many pages the list takes.
func TestProjectDeletionRemovesEveryPageOfCustomDomains(t *testing.T) {
	domains := &fakeDomains{}
	for i := range 250 {
		domains.rows = append(domains.rows, domainOf("web", "production", fmt.Sprintf("d%03d.web.example.org", i), "active"))
	}
	deleter := domainsDeleter(&stepLog{}, domains, &fakeDeleteProjectStore{})

	_, err := deleter.Delete(context.Background(), projects.ProjectDeleteInput{TenantID: "tn-1", ProjectID: "p-1", ProjectName: "web"})

	if !errors.Is(err, projects.ErrDeletionWaiting) {
		t.Fatalf("the attempt returned %v, want it to wait for the provisioner", err)
	}
	for _, d := range domains.rows {
		if d.Status != "removing" {
			t.Fatalf("%s is %s after the attempt, want every one of the 250 in removing", d.Domain, d.Status)
		}
	}
}

// A status move that fails is a failed attempt, not a wait: the worker backs off and reads
// the domain again.
func TestProjectDeletionFailsWhenADomainCannotBeHandedOver(t *testing.T) {
	refused := errors.New("domain app.web.example.org not in expected status active")
	domains := &fakeDomains{
		rows:          []ports.CustomDomain{domainOf("web", "production", "app.web.example.org", "active")},
		transitionErr: refused,
	}
	deleter := domainsDeleter(&stepLog{}, domains, &fakeDeleteProjectStore{})

	_, err := deleter.Delete(context.Background(), projects.ProjectDeleteInput{TenantID: "tn-1", ProjectID: "p-1", ProjectName: "web"})

	if !errors.Is(err, refused) || errors.Is(err, projects.ErrDeletionWaiting) {
		t.Errorf("the attempt returned %v, want the refused move as a failure", err)
	}
}
