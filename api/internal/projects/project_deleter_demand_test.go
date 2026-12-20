// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projects

import (
	"context"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
)

// admittedDemands holds the CPU and memory admitted per environment, as
// placement records them in environment_demands.
type admittedDemands struct {
	rows       map[string]bool
	lock       *trackingLocker
	outsideRun int
}

func (a *admittedDemands) DeleteEnvironmentDemand(_ context.Context, _ db.DBTX, tenantID, projectID, env string) error {
	if !a.lock.held {
		a.outsideRun++
	}
	delete(a.rows, tenantID+"/"+projectID+"/"+env)
	return nil
}

// trackingLocker reports whether an environment lock is held.
type trackingLocker struct{ held bool }

func (l *trackingLocker) WithLock(_ context.Context, _, _, _ string, fn func(tx db.DBTX) error) error {
	l.held = true
	defer func() { l.held = false }()
	return fn(nil)
}

// A deleted environment forgets the demand it had admitted on its cell, in the
// same locked step that deletes its environment target, so one recreated
// under the same name is measured from nothing instead of inheriting the old
// size (#1027). Other environments keep theirs.
func TestProjectDeleter_DeletedEnvironmentsForgetTheirAdmittedDemand(t *testing.T) {
	lock := &trackingLocker{}
	demands := &admittedDemands{lock: lock, rows: map[string]bool{
		"tn-1/my-app/production": true, "tn-1/my-app/staging": true, "tn-1/other/production": true,
	}}
	deleter := NewProjectDeleter(ProjectDeleterDeps{
		BuildStore: &fakeBuildStoreDeleter{},
		EnvTargetStore: &fakeEnvTargetStoreDeleter{targets: []store.EnvironmentTarget{
			{TenantID: "tn-1", ProjectID: "my-app", Environment: "production"},
			{TenantID: "tn-1", ProjectID: "my-app", Environment: "staging"},
		}},
		ProjectStore: &fakeProjectStoreDeleter{},
		Locker:       lock,
		GitOps:       &fakeGitOpsDeleter{},
		Demands:      demands,
	})

	if _, err := deleter.Delete(context.Background(), ProjectDeleteInput{TenantID: "tn-1", ProjectID: "proj-uuid", ProjectName: "my-app"}); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	if demands.rows["tn-1/my-app/production"] || demands.rows["tn-1/my-app/staging"] {
		t.Errorf("the deleted environments kept their demand: %v", demands.rows)
	}
	if !demands.rows["tn-1/other/production"] {
		t.Errorf("another project's demand was deleted: %v", demands.rows)
	}
	if demands.outsideRun != 0 {
		t.Errorf("%d demand deletes ran outside the environment lock", demands.outsideRun)
	}
}
