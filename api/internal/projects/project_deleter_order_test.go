// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projects_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/projects"
)

// The deletion worker runs these steps again on every attempt (#1011), so their order and
// what may fail matter. On preprod, with no Argo CD controller on cell-1, every project
// delete timed out in the prune sync after removing the GitOps paths and before taking the
// environments off the tenant: the Applications and their pods stayed.

// stepLog records, in order, the calls that change the project's footprint.
type stepLog struct{ calls []string }

type loggedEnvironments struct{ log *stepLog }

func (e loggedEnvironments) RemoveProjectEnvironments(_ context.Context, _, _, environment string) error {
	e.log.calls = append(e.log.calls, "tenant:"+environment)
	return nil
}
func (e loggedEnvironments) HasProjectEnvironment(context.Context, string, string, string) (bool, error) {
	return true, nil
}

type loggedGitOps struct{ log *stepLog }

func (g loggedGitOps) Push(context.Context, deploycontracts.GitOpsPushOpts) (string, error) {
	return "", nil
}
func (g loggedGitOps) Remove(_ context.Context, opts deploycontracts.GitOpsRemoveOpts) (string, error) {
	g.log.calls = append(g.log.calls, "gitops:"+opts.Environment)
	return "sha", nil
}

func orderedDeleter(log *stepLog, projectStore *fakeDeleteProjectStore) *projects.ProjectDeleter {
	targets := newFakeDeleteEnvTargetStore()
	targets.targets = []store.EnvironmentTarget{
		{TenantID: "tn-1", ProjectID: "web", Environment: "production"},
		{TenantID: "tn-1", ProjectID: "web", Environment: "preview"},
	}
	return projects.NewProjectDeleter(projects.ProjectDeleterDeps{
		BuildStore:     newFakeDeleteBuildStore(),
		EnvTargetStore: targets,
		ProjectStore:   projectStore,
		Locker:         &fakeDeleteLocker{},
		GitOps:         loggedGitOps{log},
		Environments:   loggedEnvironments{log},
	})
}

// The environments leave the tenant first: from then on the operator deletes their
// Applications, and resources-finalizer takes the workloads down, whatever a later step does.
func TestProjectDeleterTakesTheEnvironmentsOffTheTenantBeforeTheGitOpsPaths(t *testing.T) {
	log := &stepLog{}
	deleter := orderedDeleter(log, &fakeDeleteProjectStore{})

	if _, err := deleter.Delete(context.Background(), projects.ProjectDeleteInput{TenantID: "tn-1", ProjectID: "p-1", ProjectName: "web"}); err != nil {
		t.Fatal(err)
	}

	want := "tenant:,gitops:preview,gitops:production"
	if got := strings.Join(log.calls, ","); got != want {
		t.Fatalf("steps %s, want %s", got, want)
	}
}

// A cell that does not reconcile does not hold the delete: the deleter has no Argo CD
// client and asks for no prune sync (before #1011 it asked for one per environment and
// failed the delete when the cell's Argo CD did not start it). The operator deletes the
// Applications once the environments leave the tenant.
func TestProjectDeleterFinishesWithoutArgoCD(t *testing.T) {
	log := &stepLog{}
	projectStore := &fakeDeleteProjectStore{}
	deleter := orderedDeleter(log, projectStore)

	_, err := deleter.Delete(context.Background(), projects.ProjectDeleteInput{TenantID: "tn-1", ProjectID: "p-1", ProjectName: "web"})

	if err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	if !projectStore.deleted {
		t.Error("the project row was kept")
	}
	if got := strings.Join(log.calls, ","); !strings.HasPrefix(got, "tenant:") {
		t.Errorf("steps %s: the environments did not leave the tenant first", got)
	}
}

// Deleting the project row is the last step and marks the deletion done; if it fails the
// deletion has not finished and is tried again.
func TestProjectDeleterFailsWhenTheProjectRowStays(t *testing.T) {
	deleter := orderedDeleter(&stepLog{}, &fakeDeleteProjectStore{deleteErr: errors.New("connection reset")})

	_, err := deleter.Delete(context.Background(), projects.ProjectDeleteInput{TenantID: "tn-1", ProjectID: "p-1", ProjectName: "web"})

	if err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("delete with a project row that stays answered %v, want the cause", err)
	}
}
