// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environments

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	apiv1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// TenantPlacementReader reads the cell a tenant is placed in and its plan.
type TenantPlacementReader interface {
	TenantPlacement(ctx context.Context, tenantID string) (cellID, plan string, err error)
}

// CellDeliveryReader reads how a cell receives its releases.
type CellDeliveryReader interface {
	CellDelivery(ctx context.Context, cellID string) (placement.CellDelivery, error)
}

// DeliveryEnvironmentRegistrar gives an environment its UUID and placement in the delivery
// outbox (store.PostgresDeliveryOutbox).
type DeliveryEnvironmentRegistrar interface {
	RegisterEnvironment(ctx context.Context, tenantID, projectID, environment, cellID string) (ports.DeliveryEnvironment, error)
}

// PlanLimitReader reads a plan's hard cap for a metric: -1 is unlimited and 0 a plan
// without the metric (store.PlanLimitsStore).
type PlanLimitReader interface {
	GetLimits(ctx context.Context, plan, metric string) (hard, soft int, err error)
}

// EnvironmentEntryWriter writes the environment's entry on the Tenant CR, with or without
// the delivery record (tenancy.TenantCRManager).
type EnvironmentEntryWriter interface {
	AddEnvironment(ctx context.Context, tenantID, project, envName string) error
	AddDeliveredEnvironment(ctx context.Context, tenantID, project, envName string, delivery apiv1.EnvironmentDelivery) error
	HasProjectEnvironment(ctx context.Context, tenantID, project, envName string) (bool, error)
}

// DeliveryRegistration creates environments. In a cell that delivers through GitOps it adds
// the entry as before. In a cell that delivers by operator it registers the environment in
// the delivery outbox first, so the environment has its UUID and placement before any build
// of it can activate, and adds the entry with the delivery record the tenant controller
// projects into the cell. An environment that already exists is never registered: it keeps
// the path it was created on.
type DeliveryRegistration struct {
	Entries EnvironmentEntryWriter
	Tenants TenantPlacementReader
	Cells   CellDeliveryReader
	// Registrar and Plans are nil without a database: an environment of a cell that
	// delivers by operator is then refused.
	Registrar DeliveryEnvironmentRegistrar
	Plans     PlanLimitReader
}

// AddEnvironment creates the environment on the path its tenant's cell delivers by. It
// returns ports.ErrEnvironmentExists, and registers nothing, when the environment exists.
func (d *DeliveryRegistration) AddEnvironment(ctx context.Context, tenantID, project, envName string) error {
	cellID, plan, err := d.Tenants.TenantPlacement(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("environment %s/%s: %w", project, envName, err)
	}
	// A tenant without a cell is on the legacy single cluster, which delivers through GitOps.
	if cellID == "" {
		return d.Entries.AddEnvironment(ctx, tenantID, project, envName)
	}
	mode, err := d.Cells.CellDelivery(ctx, cellID)
	if err != nil {
		return fmt.Errorf("environment %s/%s: %w", project, envName, err)
	}
	if mode != placement.DeliveryOperator {
		return d.Entries.AddEnvironment(ctx, tenantID, project, envName)
	}

	exists, err := d.Entries.HasProjectEnvironment(ctx, tenantID, project, envName)
	if err != nil {
		return fmt.Errorf("environment %s/%s: %w", project, envName, err)
	}
	if exists {
		return ports.ErrEnvironmentExists
	}
	if d.Registrar == nil || d.Plans == nil {
		return fmt.Errorf("environment %s/%s: cell %s delivers by operator and the API has no database to register it in", project, envName, cellID)
	}
	limits, err := d.limits(ctx, plan)
	if err != nil {
		return fmt.Errorf("environment %s/%s: %w", project, envName, err)
	}
	registered, err := d.Registrar.RegisterEnvironment(ctx, tenantID, project, envName, cellID)
	if err != nil {
		return fmt.Errorf("environment %s/%s: %w", project, envName, err)
	}
	if registered.CellID != cellID {
		return fmt.Errorf("environment %s/%s: it is registered in cell %s and its tenant is placed in %s", project, envName, registered.CellID, cellID)
	}
	return d.Entries.AddDeliveredEnvironment(ctx, tenantID, project, envName, apiv1.EnvironmentDelivery{
		Identity:       apiv1.EnvironmentIdentity{TenantID: tenantID, ProjectID: project, EnvironmentUID: registered.UID},
		CellID:         registered.CellID,
		PlacementEpoch: registered.PlacementEpoch,
		ExecutionProfile: apiv1.ExecutionProfile{
			ServiceAccountName: manifests.AppServiceAccountName,
			PriorityClassName:  apiv1.PlanTier(plan).PriorityClass().Name,
		},
		Limits: limits,
	})
}

// errNoFiniteLimit is a plan without a finite cap for a metric the cell bounds every
// environment by.
var errNoFiniteLimit = errors.New("the plan has no finite limit")

// limits are the plan's caps the cell holds the environment's workloads to: the replicas of a
// service, and a container's CPU and memory, none above what the plan allows the tenant. The
// ephemeral storage of a container is the one every app container is rendered with.
func (d *DeliveryRegistration) limits(ctx context.Context, plan string) (apiv1.EnvironmentLimits, error) {
	hardCap := func(metric string) (int, error) {
		hard, _, err := d.Plans.GetLimits(ctx, plan, metric)
		if err != nil {
			return 0, err
		}
		if hard <= 0 {
			return 0, fmt.Errorf("%w: plan %q, %s", errNoFiniteLimit, plan, metric)
		}
		return hard, nil
	}
	replicas, err := hardCap("max_replicas_per_service")
	if err != nil {
		return apiv1.EnvironmentLimits{}, err
	}
	cpu, err := hardCap("vcpu_millicores")
	if err != nil {
		return apiv1.EnvironmentLimits{}, err
	}
	memory, err := hardCap("ram_mb")
	if err != nil {
		return apiv1.EnvironmentLimits{}, err
	}
	storage, err := resource.ParseQuantity(manifests.AppEphemeralStorageLimit)
	if err != nil {
		return apiv1.EnvironmentLimits{}, fmt.Errorf("the app ephemeral storage limit %q: %w", manifests.AppEphemeralStorageLimit, err)
	}
	return apiv1.EnvironmentLimits{
		MaxReplicas:               int32(min(replicas, 1<<31-1)), //nolint:gosec // bounded above
		ContainerCPU:              *resource.NewMilliQuantity(int64(cpu), resource.DecimalSI),
		ContainerMemory:           *resource.NewQuantity(int64(memory)<<20, resource.BinarySI),
		ContainerEphemeralStorage: storage,
	}, nil
}
