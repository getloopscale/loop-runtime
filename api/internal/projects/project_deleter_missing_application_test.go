// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projects

import (
	"context"
	"errors"
	"testing"
)

// failingSync answers like Argo CD does for an Application that does not
// exist: the credentials are refused, on every attempt.
type failingSync struct{ calls int }

func (f *failingSync) TriggerSync(context.Context, string) error {
	f.calls++
	return errors.New("[DEPLOY_SERVICE_AUTH_FAILED] deploy service credentials rejected")
}
func (f *failingSync) TerminateOperation(context.Context, string) error { return nil }

// tenantEnvironments is the tenant as the deleter sees it: which
// (project, environment) pairs it lists.
type tenantEnvironments struct {
	listed  map[string]bool
	readErr error
}

func (t *tenantEnvironments) HasProjectEnvironment(_ context.Context, _, project, environment string) (bool, error) {
	if t.readErr != nil {
		return false, t.readErr
	}
	return t.listed[project+"/"+environment], nil
}
func (t *tenantEnvironments) RemoveProjectEnvironments(context.Context, string, string, string) error {
	return nil
}

func deleterWith(sync *failingSync, envs ProjectDeleteEnvironments, projectStore *fakeProjectStoreDeleter) *ProjectDeleter {
	return NewProjectDeleter(ProjectDeleterDeps{
		BuildStore:     &fakeBuildStoreDeleter{},
		EnvTargetStore: &fakeEnvTargetStoreDeleter{},
		ProjectStore:   projectStore,
		Locker:         &fakeLockerDeleter{},
		GitOps:         &fakeGitOpsDeleter{},
		Sync:           sync,
		Environments:   envs,
	})
}

var deleteOneEnvironment = ProjectDeleteInput{TenantID: "tn-1", ProjectID: "proj-uuid", ProjectName: "my-app", Environment: "production"}

// A deploy that failed can leave the tenant without the environment, and then
// the operator has already removed the Application. The prune sync of an
// Application that is gone failed three times and the delete answered 500.
func TestProjectDeleter_EnvironmentTheTenantNoLongerListsIsDeletedWithoutASync(t *testing.T) {
	sync := &failingSync{}
	deleter := deleterWith(sync, &tenantEnvironments{listed: map[string]bool{}}, &fakeProjectStoreDeleter{})

	if _, err := deleter.Delete(context.Background(), deleteOneEnvironment); err != nil {
		t.Fatalf("delete failed although no Application is left to prune: %v", err)
	}
	if sync.calls != 0 {
		t.Errorf("prune sync was requested %d times for an Application the tenant no longer has", sync.calls)
	}
}

func TestProjectDeleter_SyncFailureStillFailsTheDeleteWhileTheTenantListsTheEnvironment(t *testing.T) {
	sync := &failingSync{}
	deleter := deleterWith(sync, &tenantEnvironments{listed: map[string]bool{"my-app/production": true}}, &fakeProjectStoreDeleter{})

	if _, err := deleter.Delete(context.Background(), deleteOneEnvironment); err == nil {
		t.Fatal("delete succeeded although the Application exists and its prune sync failed")
	}
	if sync.calls == 0 {
		t.Error("prune sync was never requested")
	}
}

func TestProjectDeleter_TenantThatCannotBeReadStillRequestsTheSync(t *testing.T) {
	sync := &failingSync{}
	deleter := deleterWith(sync, &tenantEnvironments{readErr: errors.New("apiserver unavailable")}, &fakeProjectStoreDeleter{})

	if _, err := deleter.Delete(context.Background(), deleteOneEnvironment); err == nil {
		t.Fatal("delete succeeded without knowing whether an Application is left")
	}
	if sync.calls == 0 {
		t.Error("prune sync was skipped on a tenant that could not be read")
	}
}
