// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projects_test

import (
	"context"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/projects"
)

type recordingDeletions struct {
	got []ports.ProjectDeletionRequest
}

func (r *recordingDeletions) Request(_ context.Context, in ports.ProjectDeletionRequest) (ports.ProjectDeletion, error) {
	r.got = append(r.got, in)
	return ports.ProjectDeletion{ID: "op-1", ProjectName: in.ProjectName, State: ports.ProjectDeletionDeleting}, nil
}
func (r *recordingDeletions) Get(context.Context, string, string) (*ports.ProjectDeletion, error) {
	return nil, nil
}
func (r *recordingDeletions) ListActive(context.Context, string) ([]ports.ProjectDeletion, error) {
	return nil, nil
}

// The environments a project has when its deletion is asked are recorded with it: the
// targets are deleted in the first attempt, and a retry still has to remove their GitOps
// paths.
func TestSchedulerRecordsTheEnvironmentsOfTheProject(t *testing.T) {
	targets := newFakeDeleteEnvTargetStore()
	targets.targets = []store.EnvironmentTarget{
		{TenantID: "tn-1", ProjectID: "web", Environment: "production"},
		{TenantID: "tn-1", ProjectID: "web", Environment: "preview"},
	}
	deletions := &recordingDeletions{}
	scheduler := projects.DeletionScheduler{Store: deletions, Targets: targets}

	if _, err := scheduler.Schedule(context.Background(), ports.ProjectDeletionRequest{TenantID: "tn-1", ProjectID: "p-1", ProjectName: "web"}); err != nil {
		t.Fatal(err)
	}
	if _, err := scheduler.Schedule(context.Background(), ports.ProjectDeletionRequest{TenantID: "tn-1", ProjectID: "p-1", ProjectName: "web", Environment: "preview"}); err != nil {
		t.Fatal(err)
	}

	if got := strings.Join(deletions.got[0].Environments, ","); got != "preview,production" {
		t.Errorf("whole project recorded environments %q", got)
	}
	if got := strings.Join(deletions.got[1].Environments, ","); got != "preview" {
		t.Errorf("one environment recorded %q", got)
	}
}
