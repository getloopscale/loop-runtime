// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projects_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/projects"
)

// fakeRegistry is the tenant registry: the project's repositories, and the ones deleted.
type fakeRegistry struct {
	repositories  []string
	unnamedPushes int
	deleted       []string
	deleteErr     error
}

func (r *fakeRegistry) UnnamedPushes(_ context.Context, tenantID, projectName, projectID string) (int, error) {
	return r.unnamedPushes, nil
}

func (r *fakeRegistry) RepositoriesOf(_ context.Context, tenantID, projectName, projectID string) ([]string, error) {
	return r.repositories, nil
}

func (r *fakeRegistry) DeleteRepository(_ context.Context, path string) error {
	if r.deleteErr != nil {
		return r.deleteErr
	}
	r.deleted = append(r.deleted, path)
	return nil
}

func registryDeleter(log *stepLog, registry *fakeRegistry, projectStore *fakeDeleteProjectStore) *projects.ProjectDeleter {
	return projects.NewProjectDeleter(projects.ProjectDeleterDeps{
		BuildStore:     newFakeDeleteBuildStore(),
		EnvTargetStore: newFakeDeleteEnvTargetStore(),
		ProjectStore:   projectStore,
		Locker:         &fakeDeleteLocker{},
		GitOps:         loggedGitOps{log},
		Environments:   loggedEnvironments{log},
		Registry:       registry,
	})
}

// A deleted project leaves no image repository behind (#1018): on staging they filled the
// registry until every new account's build was refused with 413.
func TestProjectDeleterDeletesTheProjectRepositoriesBeforeTheRow(t *testing.T) {
	registry := &fakeRegistry{repositories: []string{"tn-1/web-api", "tn-1/web-front"}}
	projectStore := &fakeDeleteProjectStore{}
	deleter := registryDeleter(&stepLog{}, registry, projectStore)

	if _, err := deleter.Delete(context.Background(), projects.ProjectDeleteInput{TenantID: "tn-1", ProjectID: "p-1", ProjectName: "web"}); err != nil {
		t.Fatal(err)
	}

	if got := strings.Join(registry.deleted, ","); got != "tn-1/web-api,tn-1/web-front" {
		t.Errorf("deleted repositories %s, want both of the project", got)
	}
	if !projectStore.deleted {
		t.Error("the project row was kept")
	}
}

// A repository that cannot be deleted keeps the project row, so the deletion is tried again
// and the repository found again from the project's builds.
func TestProjectDeleterKeepsTheRowWhileARepositoryStays(t *testing.T) {
	registry := &fakeRegistry{repositories: []string{"tn-1/web-api"}, deleteErr: errors.New("AccessDeniedException")}
	projectStore := &fakeDeleteProjectStore{}
	deleter := registryDeleter(&stepLog{}, registry, projectStore)

	_, err := deleter.Delete(context.Background(), projects.ProjectDeleteInput{TenantID: "tn-1", ProjectID: "p-1", ProjectName: "web"})

	if err == nil || !strings.Contains(err.Error(), "AccessDeniedException") {
		t.Fatalf("delete answered %v, want the registry's refusal", err)
	}
	if projectStore.deleted {
		t.Error("the project row went while its repository stays")
	}
}

// A build that pushed and names no app pushed to a repository the deletion cannot name
// (#1018). The deletion fails, keeps the row and says why, instead of ending done with the
// repository left behind.
func TestProjectDeleterFailsWhenAPushNamesNoRepository(t *testing.T) {
	registry := &fakeRegistry{repositories: []string{"tn-1/web-api"}, unnamedPushes: 2}
	projectStore := &fakeDeleteProjectStore{}
	deleter := registryDeleter(&stepLog{}, registry, projectStore)

	_, err := deleter.Delete(context.Background(), projects.ProjectDeleteInput{TenantID: "tn-1", ProjectID: "p-1", ProjectName: "web"})

	if err == nil || !strings.Contains(err.Error(), "2 succeeded builds of web or of a project sharing its repository paths name no app") {
		t.Fatalf("delete answered %v, want the builds whose repositories cannot be named", err)
	}
	if got := strings.Join(registry.deleted, ","); got != "tn-1/web-api" {
		t.Errorf("deleted %q, want the repositories that can be named deleted first", got)
	}
	if projectStore.deleted {
		t.Error("the project row went while repositories it cannot name stay")
	}
}

// Deleting one environment keeps the project and its repositories: the other environments
// run the same images.
func TestProjectDeleterKeepsTheRepositoriesWhenOneEnvironmentGoes(t *testing.T) {
	registry := &fakeRegistry{repositories: []string{"tn-1/web-api"}}
	deleter := registryDeleter(&stepLog{}, registry, &fakeDeleteProjectStore{})

	if _, err := deleter.Delete(context.Background(), projects.ProjectDeleteInput{TenantID: "tn-1", ProjectID: "p-1", ProjectName: "web", Environment: "preview"}); err != nil {
		t.Fatal(err)
	}
	if len(registry.deleted) != 0 {
		t.Errorf("deleting one environment deleted repositories %v", registry.deleted)
	}
}

// A retry deletes the environments read when the delete was asked, also when an earlier
// attempt already removed their environment targets and stopped on a later step.
func TestProjectDeleterRetryDeletesTheEnvironmentsItWasAskedFor(t *testing.T) {
	log := &stepLog{}
	deleter := registryDeleter(log, &fakeRegistry{}, &fakeDeleteProjectStore{})

	_, err := deleter.Delete(context.Background(), projects.ProjectDeleteInput{
		TenantID: "tn-1", ProjectID: "p-1", ProjectName: "web", Environments: []string{"production", "preview"},
	})

	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(log.calls, ","); got != "tenant:,gitops:preview,gitops:production" {
		t.Errorf("steps %s, want the two environments asked for", got)
	}
}

// The worker shows where the deletion is.
func TestProjectDeleterReportsItsSteps(t *testing.T) {
	var steps []string
	deleter := registryDeleter(&stepLog{}, &fakeRegistry{}, &fakeDeleteProjectStore{})

	_, err := deleter.Delete(context.Background(), projects.ProjectDeleteInput{
		TenantID: "tn-1", ProjectID: "p-1", ProjectName: "web", Environments: []string{"production"},
		Progress: func(step string) { steps = append(steps, step) },
	})

	if err != nil {
		t.Fatal(err)
	}
	want := "stop_deploys,tenant_environments,gitops_paths,project_links,registry_repositories,project_row"
	if got := strings.Join(steps, ","); got != want {
		t.Errorf("steps reported %s, want %s", got, want)
	}
}
