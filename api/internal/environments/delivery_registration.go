// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environments

import (
	"context"
	"errors"
	"fmt"
	"slices"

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
	AuthorizeDeliveryHosts(ctx context.Context, tenantID, project, envName string, hosts []string) (bool, error)
}

// ActiveDomainLister lists the custom domains of an app the renderer routes: those active or
// being provisioned (store.PostgresDomainStore).
type ActiveDomainLister interface {
	ListActiveByApp(ctx context.Context, tenantID, project, app, env string) ([]ports.CustomDomain, error)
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
	// Domains are the custom domains the renderer gives each app a route for
	// (deploycontracts.BuildManifestApps reads the same).
	Domains ActiveDomainLister
	// BaseDomain is the domain the renderer gives app hostnames under (config.Config.BaseDomain).
	BaseDomain string
	// LeanResources is the renderer's (config.Config.LeanResources): the container limits
	// it writes must fit inside the environment's bounds.
	LeanResources bool
}

// AddEnvironment creates the environment on the path its tenant's cell delivers by. It
// returns ports.ErrEnvironmentExists, and registers nothing, when the environment exists.
func (d *DeliveryRegistration) AddEnvironment(ctx context.Context, tenantID, project, envName string) error {
	_, err := d.CreateEnvironment(ctx, tenantID, project, envName)
	return err
}

// CreateEnvironment is AddEnvironment reporting where the environment was placed.
func (d *DeliveryRegistration) CreateEnvironment(ctx context.Context, tenantID, project, envName string) (ports.CreatedEnvironment, error) {
	cellID, plan, err := d.Tenants.TenantPlacement(ctx, tenantID)
	if err != nil {
		return ports.CreatedEnvironment{}, fmt.Errorf("environment %s/%s: %w", project, envName, err)
	}
	// A tenant without a cell is on the legacy single cluster, which delivers through GitOps.
	if cellID == "" {
		return ports.CreatedEnvironment{}, d.Entries.AddEnvironment(ctx, tenantID, project, envName)
	}
	mode, err := d.Cells.CellDelivery(ctx, cellID)
	if err != nil {
		return ports.CreatedEnvironment{}, fmt.Errorf("environment %s/%s: %w", project, envName, err)
	}
	if mode != placement.DeliveryOperator {
		if err := d.Entries.AddEnvironment(ctx, tenantID, project, envName); err != nil {
			return ports.CreatedEnvironment{}, err
		}
		return ports.CreatedEnvironment{CellID: cellID}, nil
	}

	exists, err := d.Entries.HasProjectEnvironment(ctx, tenantID, project, envName)
	if err != nil {
		return ports.CreatedEnvironment{}, fmt.Errorf("environment %s/%s: %w", project, envName, err)
	}
	if exists {
		return ports.CreatedEnvironment{}, ports.ErrEnvironmentExists
	}
	if d.Registrar == nil || d.Plans == nil {
		return ports.CreatedEnvironment{}, fmt.Errorf("environment %s/%s: cell %s delivers by operator and the API has no database to register it in", project, envName, cellID)
	}
	limits, err := d.limits(ctx, plan)
	if err != nil {
		return ports.CreatedEnvironment{}, fmt.Errorf("environment %s/%s: %w", project, envName, err)
	}
	registered, err := d.Registrar.RegisterEnvironment(ctx, tenantID, project, envName, cellID)
	if err != nil {
		return ports.CreatedEnvironment{}, fmt.Errorf("environment %s/%s: %w", project, envName, err)
	}
	if registered.CellID != cellID {
		return ports.CreatedEnvironment{}, fmt.Errorf("environment %s/%s: it is registered in cell %s and its tenant is placed in %s", project, envName, registered.CellID, cellID)
	}
	err = d.Entries.AddDeliveredEnvironment(ctx, tenantID, project, envName, apiv1.EnvironmentDelivery{
		Identity:       apiv1.EnvironmentIdentity{TenantID: tenantID, ProjectID: project, EnvironmentUID: registered.UID},
		CellID:         registered.CellID,
		PlacementEpoch: registered.PlacementEpoch,
		ExecutionProfile: apiv1.ExecutionProfile{
			ServiceAccountName: manifests.AppServiceAccountName,
			PriorityClassName:  apiv1.PlanTier(plan).PriorityClass().Name,
		},
		Limits: limits,
	})
	if err != nil {
		return ports.CreatedEnvironment{}, err
	}
	return ports.CreatedEnvironment{UID: registered.UID, CellID: registered.CellID}, nil
}

// AuthorizeAppHosts adds the hosts the renderer routes each app at to the delivery record of
// the environment, before a release of those apps is built: a cell that delivers by operator
// admits routes and certificates only for the hosts of the environment's registration. A
// routed app gives its platform hostname and each custom domain the renderer gives it a route
// for (the domain's root in the release), each host once. A worker has no route and adds
// none. An environment without a delivery record is left as it is, and its custom domains are
// not read.
func (d *DeliveryRegistration) AuthorizeAppHosts(ctx context.Context, tenantID, project, envName string, apps []ports.DeployedApp) error {
	if d.BaseDomain == "" {
		return fmt.Errorf("environment %s/%s: no base domain to name the apps' hosts under", project, envName)
	}
	var hosts, routed []string
	for _, app := range apps {
		if host, ok := manifests.AppHost(tenantID, project, app.Name, app.Type, envName, d.BaseDomain); ok {
			hosts = appendHost(hosts, host)
			routed = append(routed, app.Name)
		}
	}
	if len(hosts) == 0 {
		return nil
	}
	delivered, err := d.Entries.AuthorizeDeliveryHosts(ctx, tenantID, project, envName, hosts)
	if err != nil {
		return fmt.Errorf("environment %s/%s: authorize the apps' hosts: %w", project, envName, err)
	}
	if !delivered {
		return nil
	}
	domains, err := d.domainHosts(ctx, tenantID, project, envName, routed)
	if err != nil {
		return fmt.Errorf("environment %s/%s: %w", project, envName, err)
	}
	if len(domains) == 0 {
		return nil
	}
	if _, err := d.Entries.AuthorizeDeliveryHosts(ctx, tenantID, project, envName, domains); err != nil {
		return fmt.Errorf("environment %s/%s: authorize the apps' custom domains: %w", project, envName, err)
	}
	return nil
}

// domainHosts are the custom domains the renderer gives a route to each of the routed apps,
// each once.
func (d *DeliveryRegistration) domainHosts(ctx context.Context, tenantID, project, envName string, routed []string) ([]string, error) {
	if d.Domains == nil {
		return nil, errors.New("no domain store to read the apps' custom domains from")
	}
	var hosts []string
	for _, app := range routed {
		domains, err := d.Domains.ListActiveByApp(ctx, tenantID, project, app, envName)
		if err != nil {
			return nil, fmt.Errorf("read the custom domains of app %s: %w", app, err)
		}
		for _, domain := range domains {
			hosts = appendHost(hosts, domain.Domain)
		}
	}
	return hosts, nil
}

// appendHost is hosts with host at the end, unless hosts holds it.
func appendHost(hosts []string, host string) []string {
	if slices.Contains(hosts, host) {
		return hosts
	}
	return append(hosts, host)
}

// limits are the bounds the cell holds the environment's workloads to, from the plan's caps
// (manifests.DeliveryLimits).
func (d *DeliveryRegistration) limits(ctx context.Context, plan string) (apiv1.EnvironmentLimits, error) {
	var caps manifests.PlanCaps
	for _, c := range []struct {
		metric string
		into   *int
	}{
		{"max_replicas_per_service", &caps.MaxReplicasPerService},
		{"vcpu_millicores", &caps.VCPUMillicores},
		{"ram_mb", &caps.RAMMB},
	} {
		hard, _, err := d.Plans.GetLimits(ctx, plan, c.metric)
		if err != nil {
			return apiv1.EnvironmentLimits{}, err
		}
		*c.into = hard
	}
	limits, err := manifests.DeliveryLimits(caps, d.LeanResources)
	if err != nil {
		return apiv1.EnvironmentLimits{}, fmt.Errorf("plan %q: %w", plan, err)
	}
	return limits, nil
}
