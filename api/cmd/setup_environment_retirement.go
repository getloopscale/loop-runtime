// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/k8s/tenancy"
	"github.com/getloopscale/loop-runtime/api/internal/projects"
	apiv1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// environmentRetirement is the deletion of environments the cells' operators deliver, for the
// project deletion worker: the outbox and the workflow runs on the worker pool, whose role
// owns the deletion functions, and the marker on the tenant's entry. nil without a tenant
// manager: no environment is then registered for delivery.
func environmentRetirement(workerPool *db.PgxAdapter, k8sDeps *K8sDeps) *projects.EnvironmentRetirement {
	if workerPool == nil || k8sDeps == nil || k8sDeps.TenantCRMgr == nil {
		return nil
	}
	return &projects.EnvironmentRetirement{
		Outbox:  &store.PostgresDeliveryOutbox{DB: workerPool},
		Reader:  workerPool,
		Runs:    &store.PostgresWorkflowRuns{DB: workerPool},
		Markers: tenantDeletionMarkers{k8sDeps.TenantCRMgr},
	}
}

// tenantDeletionMarkers writes a deletion's marker on the Tenant entry.
type tenantDeletionMarkers struct{ tenants *tenancy.TenantCRManager }

func (m tenantDeletionMarkers) MarkEnvironmentDeletion(ctx context.Context, tenantID, project, environment string, marker projects.DeletionMarker) (bool, error) {
	return m.tenants.SetEnvironmentDeletion(ctx, tenantID, project, environment, apiv1.EnvironmentDeletion{
		Epoch: marker.Epoch, Revision: marker.Revision, Cells: marker.Cells,
	})
}
