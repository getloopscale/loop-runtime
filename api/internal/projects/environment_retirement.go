// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projects

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// ErrDeletionWaiting is an attempt that stopped because the deletion waits on something
// other processes finish: the environment's workflow runs to settle, its cells to confirm
// the retirement, or the domain provisioner to remove its custom domains. The worker tries
// again soon, without counting it as a failure.
var ErrDeletionWaiting = errors.New("the deletion waits for the environment's runs, cells or custom domains")

// RetirementOutbox is the delivery outbox as the deletion of an environment needs it. It runs
// on the worker pool: the deletion functions are the worker role's.
type RetirementOutbox interface {
	// LiveEnvironment is the environment registered for delivery under the name; false for an
	// environment of a GitOps cell, or one whose deletion already completed.
	LiveEnvironment(ctx context.Context, q db.DBTX, tenantID, projectID, environment string) (ports.DeliveryEnvironment, bool, error)
	// LiveEnvironmentsOfProject lists the project's environments registered for delivery whose
	// deletion has not completed, deployed or not.
	LiveEnvironmentsOfProject(ctx context.Context, q db.DBTX, tenantID, projectID string) ([]ports.DeliveryEnvironment, error)
	RecordDeletion(ctx context.Context, in ports.DeliveryDeletionRequest) (ports.DeliveryDeletion, error)
	DeletionCells(ctx context.Context, tenantID, environmentUID string) ([]ports.DeliveryDeletionCell, error)
}

// RetirementRuns are the workflow runs of an environment as its deletion stops them.
type RetirementRuns interface {
	UnsettledInEnvironment(ctx context.Context, tenantID, environmentUID string) ([]ports.UnsettledRun, error)
	// Cancel asks a run to stop. A run already cancelling or terminal is left as it is.
	Cancel(ctx context.Context, tenantID, runID string) (ports.WorkflowRun, error)
}

// DeletionMarker is the deletion's key in the delivery outbox and the cells it waits for, as
// the Tenant entry of the environment records it.
type DeletionMarker struct {
	Epoch    int64
	Revision int64
	Cells    []string
}

// DeletionMarkers writes the deletion marker on the delivery record of the environment's
// Tenant entry. The tenant controller then tombstones the environment's registration in each
// cell the marker names, and the cells retire it. It reports whether the entry has a delivery
// record.
type DeletionMarkers interface {
	MarkEnvironmentDeletion(ctx context.Context, tenantID, project, environment string, marker DeletionMarker) (bool, error)
}

// EnvironmentRetirement deletes an environment its cells' operators deliver, in the order the
// cells need (formal/delivery/DeliveryProtocol.tla Delete and ConfirmDeleted):
//
//  1. record the deletion in the outbox, which takes no other operation or workflow run of
//     the environment from then on (LD040) and sends each cell a retire command the cell
//     holds until its registration carries the tombstone;
//  2. cancel every workflow run of the environment;
//  3. wait until each run is terminal, its reservation released and its cell reported it
//     stopped;
//  4. write the deletion marker on the Tenant entry, which leads to the tombstones and the
//     cells' retirement;
//  5. wait until every cell confirmed its retirement.
//
// Only then may the environment leave the Tenant: the marker on its entry is what keeps the
// tombstones coming. Each step is idempotent, so an attempt that stops anywhere is taken
// again from the start.
type EnvironmentRetirement struct {
	Outbox  RetirementOutbox
	Reader  db.DBTX
	Runs    RetirementRuns
	Markers DeletionMarkers
}

// Retire carries the deletion of the environment as far as it can go now. It returns nil once
// every cell confirmed the retirement, or when the environment is not registered for delivery;
// ErrDeletionWaiting while runs or cells are still to finish.
func (r *EnvironmentRetirement) Retire(ctx context.Context, req ProjectDeleteInput, project, environment string) error {
	env, registered, err := r.Outbox.LiveEnvironment(ctx, r.Reader, req.TenantID, project, environment)
	if err != nil {
		return fmt.Errorf("project delete: read the delivery environment %s/%s: %w", project, environment, err)
	}
	if !registered {
		return nil
	}
	if req.DeletionID == "" {
		return fmt.Errorf("project delete: %s/%s is registered for delivery and the deletion has no ID to record it under", project, environment)
	}
	deletion, err := r.Outbox.RecordDeletion(ctx, deletionRequestOf(req, env))
	if err != nil {
		return fmt.Errorf("project delete: record the deletion of %s/%s in the delivery outbox: %w", project, environment, err)
	}
	if deletion.Completed {
		return nil
	}
	if err := r.settleRuns(ctx, req.TenantID, env.UID); err != nil {
		return fmt.Errorf("project delete: %s/%s: %w", project, environment, err)
	}
	cells, err := r.Outbox.DeletionCells(ctx, req.TenantID, env.UID)
	if err != nil {
		return fmt.Errorf("project delete: read the cells of the deletion of %s/%s: %w", project, environment, err)
	}
	marker := DeletionMarker{Epoch: deletion.PlacementEpoch, Revision: deletion.Revision}
	var waiting []string
	for _, c := range cells {
		marker.Cells = append(marker.Cells, c.CellID)
		if !c.Confirmed {
			waiting = append(waiting, c.CellID)
		}
	}
	if len(marker.Cells) == 0 {
		return fmt.Errorf("project delete: the deletion of %s/%s names no cell", project, environment)
	}
	if _, err := r.Markers.MarkEnvironmentDeletion(ctx, req.TenantID, project, environment, marker); err != nil {
		return fmt.Errorf("project delete: mark the deletion of %s/%s on the tenant: %w", project, environment, err)
	}
	if len(waiting) > 0 {
		return fmt.Errorf("project delete: %s/%s: cells %s have not confirmed the retirement: %w",
			project, environment, strings.Join(waiting, ", "), ErrDeletionWaiting)
	}
	// Every cell confirmed and the outbox completes the deletion with the last one: a replay
	// now reads it completed.
	return nil
}

// Environments lists the project's environments registered for delivery whose deletion has
// not completed, by name.
func (r *EnvironmentRetirement) Environments(ctx context.Context, tenantID, project string) ([]string, error) {
	envs, err := r.Outbox.LiveEnvironmentsOfProject(ctx, r.Reader, tenantID, project)
	if err != nil {
		return nil, fmt.Errorf("project delete: list the delivery environments of %s: %w", project, err)
	}
	names := make([]string, 0, len(envs))
	for _, env := range envs {
		names = append(names, env.Environment)
	}
	return names, nil
}

// settleRuns cancels every run of the environment that has not ended and reports whether any
// run has still to settle. Each cancel is its own call.
func (r *EnvironmentRetirement) settleRuns(ctx context.Context, tenantID, environmentUID string) error {
	unsettled, err := r.Runs.UnsettledInEnvironment(ctx, tenantID, environmentUID)
	if err != nil {
		return fmt.Errorf("list the workflow runs to settle: %w", err)
	}
	for _, run := range unsettled {
		if run.Terminal {
			continue
		}
		if _, err := r.Runs.Cancel(ctx, tenantID, run.RunID); err != nil {
			return fmt.Errorf("cancel workflow run %s: %w", run.RunID, err)
		}
	}
	if len(unsettled) == 0 {
		return nil
	}
	// A cancel ends a run at once only when its cell already reported it stopped; read again.
	unsettled, err = r.Runs.UnsettledInEnvironment(ctx, tenantID, environmentUID)
	if err != nil {
		return fmt.Errorf("list the workflow runs to settle: %w", err)
	}
	if len(unsettled) > 0 {
		return fmt.Errorf("%d workflow run(s), %s first in state %s, have not settled: %w",
			len(unsettled), unsettled[0].RunID, unsettled[0].State, ErrDeletionWaiting)
	}
	return nil
}

// deletionNamespace derives the outbox operation of an environment's deletion from the
// project deletion: one deletion can cover several environments, and each needs an
// operation ID of its own that stays the same on every attempt.
var deletionNamespace = uuid.MustParse("0b6c1d52-6f86-4d7e-9a43-3f1f2c4b8e57")

func deletionRequestOf(req ProjectDeleteInput, env ports.DeliveryEnvironment) ports.DeliveryDeletionRequest {
	key := req.DeletionID + "/" + env.UID
	operation := uuid.NewSHA1(deletionNamespace, []byte(key))
	return ports.DeliveryDeletionRequest{
		TenantID: req.TenantID, EnvironmentUID: env.UID, OperationID: operation.String(),
		RequestDigest: store.SnapshotDigest([]byte("delete environment " + env.UID)),
	}
}
