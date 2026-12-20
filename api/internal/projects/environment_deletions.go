// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projects

import (
	"context"
	"fmt"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// ProjectByName finds a tenant's project by its name; nil when it has none.
type ProjectByName interface {
	GetByName(ctx context.Context, tenantID, name string) (*ports.ProjectResult, error)
}

// EnvironmentDeletions lets DELETE /api/v1/environments/{name}?project= record the same
// deletion as DELETE /api/v1/projects/{name}/environments/{env}, so an environment delete
// is one operation whichever route a client calls (#1031).
type EnvironmentDeletions struct {
	Scheduler DeletionScheduler
	Projects  ProjectByName
}

// ScheduleEnvironment records the deletion of in.Environment of the project named
// in.ProjectName, or returns the one already running for it. A project the tenant does not
// have is PROJECT_NOT_FOUND.
func (e EnvironmentDeletions) ScheduleEnvironment(ctx context.Context, in ports.ProjectDeletionRequest) (ports.ProjectDeletion, error) {
	project, err := e.Projects.GetByName(ctx, in.TenantID, in.ProjectName)
	if err != nil {
		return ports.ProjectDeletion{}, fmt.Errorf("environment delete: look up project %s: %w", in.ProjectName, err)
	}
	if project == nil {
		return ports.ProjectDeletion{}, loopruntimeerrors.NewProjectNotFound(in.ProjectName)
	}
	in.ProjectID = project.ID
	return e.Scheduler.Schedule(ctx, in)
}

// ActiveEnvironment returns the running deletion of the project's environment, or nil.
func (e EnvironmentDeletions) ActiveEnvironment(ctx context.Context, tenantID, project, environment string) (*ports.ProjectDeletion, error) {
	active, err := e.Scheduler.ListActive(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("environment delete: list the running deletions: %w", err)
	}
	for i := range active {
		if active[i].ProjectName == project && active[i].Environment == environment {
			return &active[i], nil
		}
	}
	return nil, nil
}
