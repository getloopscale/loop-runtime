// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projects

import (
	"context"
	"fmt"
	"sort"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// DeletionStore records deletions and reads them back, under the caller's tenant.
type DeletionStore interface {
	Request(ctx context.Context, in ports.ProjectDeletionRequest) (ports.ProjectDeletion, error)
	Get(ctx context.Context, tenantID, id string) (*ports.ProjectDeletion, error)
	ListActive(ctx context.Context, tenantID string) ([]ports.ProjectDeletion, error)
}

// DeletionTargets lists a project's environments.
type DeletionTargets interface {
	ListByProject(ctx context.Context, tenantID, projectID string) ([]store.EnvironmentTarget, error)
}

// DeletionScheduler records the deletions the DELETE routes ask for, for the
// DeletionWorker to carry out (#1011).
type DeletionScheduler struct {
	Store   DeletionStore
	Targets DeletionTargets
}

// Schedule records a deletion, with the environments it covers as they are now, or
// returns the one already running for the same project and environment.
func (s DeletionScheduler) Schedule(ctx context.Context, in ports.ProjectDeletionRequest) (ports.ProjectDeletion, error) {
	if in.Environment != "" {
		in.Environments = []string{in.Environment}
	} else {
		targets, err := s.Targets.ListByProject(ctx, in.TenantID, in.ProjectName)
		if err != nil {
			return ports.ProjectDeletion{}, fmt.Errorf("project delete: list the environments of %s: %w", in.ProjectName, err)
		}
		in.Environments = make([]string, 0, len(targets))
		for _, t := range targets {
			in.Environments = append(in.Environments, t.Environment)
		}
		sort.Strings(in.Environments)
	}
	return s.Store.Request(ctx, in)
}

// Get reads a deletion of the tenant; nil when there is none with that id.
func (s DeletionScheduler) Get(ctx context.Context, tenantID, id string) (*ports.ProjectDeletion, error) {
	return s.Store.Get(ctx, tenantID, id)
}

// ListActive lists the tenant's running deletions.
func (s DeletionScheduler) ListActive(ctx context.Context, tenantID string) ([]ports.ProjectDeletion, error) {
	return s.Store.ListActive(ctx, tenantID)
}
