// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projects_test

import (
	"context"
	"errors"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/projects"
)

// fakeProjectRepositories models project_repositories: one row per
// (tenant, project name), removed by UnlinkRepository, which answers
// ports.ErrRepositoryNotLinked when the project has no row.
type fakeProjectRepositories struct {
	links     map[string]string // "tenant:project" -> repository full name
	unlinkErr error
}

func (f *fakeProjectRepositories) UnlinkRepository(_ context.Context, tenantID, projectName string) error {
	if f.unlinkErr != nil {
		return f.unlinkErr
	}
	key := tenantID + ":" + projectName
	if _, ok := f.links[key]; !ok {
		return ports.ErrRepositoryNotLinked
	}
	delete(f.links, key)
	return nil
}

func newDeleterWithRepositories(repos *fakeProjectRepositories, projectStore *fakeDeleteProjectStore) *projects.ProjectDeleter {
	envTargetStore := newFakeDeleteEnvTargetStore()
	envTargetStore.targets = []store.EnvironmentTarget{
		{TenantID: "tenant-1", ProjectID: "my-saas", Environment: "production"},
	}
	return projects.NewProjectDeleter(projects.ProjectDeleterDeps{
		BuildStore:     newFakeDeleteBuildStore(),
		EnvTargetStore: envTargetStore,
		ProjectStore:   projectStore,
		Locker:         &fakeDeleteLocker{},
		GitOps:         &fakeDeleteGitOps{},
		Repositories:   repos,
	})
}

// A repository row that outlived its project kept the repository bound to a
// project nobody could see, and every other project got REPO_ALREADY_LINKED.
func TestProjectDeleterDisconnectsTheRepositoryOfTheDeletedProject(t *testing.T) {
	repos := &fakeProjectRepositories{links: map[string]string{
		"tenant-1:my-saas": "acme/my-saas",
		"tenant-1:other":   "acme/other",
	}}
	projectStore := &fakeDeleteProjectStore{}

	_, err := newDeleterWithRepositories(repos, projectStore).Delete(context.Background(), projects.ProjectDeleteInput{
		TenantID: "tenant-1", ProjectID: "proj-abc", ProjectName: "my-saas",
	})

	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if _, linked := repos.links["tenant-1:my-saas"]; linked {
		t.Error("the deleted project's repository is still connected")
	}
	if repos.links["tenant-1:other"] != "acme/other" {
		t.Errorf("another project's repository was touched: %v", repos.links)
	}
	if !projectStore.deleted {
		t.Error("project record should be deleted")
	}
}

func TestProjectDeleterDeletesAProjectThatHasNoRepository(t *testing.T) {
	repos := &fakeProjectRepositories{links: map[string]string{}}
	projectStore := &fakeDeleteProjectStore{}

	_, err := newDeleterWithRepositories(repos, projectStore).Delete(context.Background(), projects.ProjectDeleteInput{
		TenantID: "tenant-1", ProjectID: "proj-abc", ProjectName: "my-saas",
	})

	if err != nil {
		t.Fatalf("a project with no repository must delete cleanly, got %v", err)
	}
	if !projectStore.deleted {
		t.Error("project record should be deleted")
	}
}

// When the disconnect fails the project record stays, so the user sees the
// project and can retry the delete instead of losing the repository for good.
func TestProjectDeleterKeepsTheProjectWhenTheRepositoryCannotBeDisconnected(t *testing.T) {
	repos := &fakeProjectRepositories{
		links:     map[string]string{"tenant-1:my-saas": "acme/my-saas"},
		unlinkErr: errors.New("connection reset"),
	}
	projectStore := &fakeDeleteProjectStore{}

	_, err := newDeleterWithRepositories(repos, projectStore).Delete(context.Background(), projects.ProjectDeleteInput{
		TenantID: "tenant-1", ProjectID: "proj-abc", ProjectName: "my-saas",
	})

	if err == nil {
		t.Fatal("expected the delete to fail when the repository cannot be disconnected")
	}
	if projectStore.deleted {
		t.Error("project record must stay so the delete can be retried")
	}
}

func TestProjectDeleterKeepsTheRepositoryWhenOneEnvironmentIsDeleted(t *testing.T) {
	repos := &fakeProjectRepositories{links: map[string]string{"tenant-1:my-saas": "acme/my-saas"}}

	_, err := newDeleterWithRepositories(repos, &fakeDeleteProjectStore{}).Delete(context.Background(), projects.ProjectDeleteInput{
		TenantID: "tenant-1", ProjectID: "proj-abc", ProjectName: "my-saas", Environment: "production",
	})

	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if repos.links["tenant-1:my-saas"] != "acme/my-saas" {
		t.Error("deleting one environment must not disconnect the project's repository")
	}
}
