// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environments

import (
	"context"
	"errors"
	"fmt"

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
	AuthorizeDeliveryRoutes(ctx context.Context, tenantID, project, envName string, hosts, secrets []string) (bool, error)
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
	// CustomDomainTLSAtEdge is the renderer's (config.Config.CustomDomainTLSAtEdge): where
	// loop-edge terminates a custom domain's TLS, the cell issues no certificate for it.
	CustomDomainTLSAtEdge bool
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

// AuthorizeAppRoutes adds what the apps' routes name to the delivery record of the
// environment, before a release of those apps is built: the host the renderer routes each
// app at, each custom domain it gives the app a route for, and the Secrets their
// certificates are written to (manifests.AuthorizationOf, from the same input the renderer
// reads). A cell that delivers by operator admits routes and certificates only for the hosts
// and Secrets of the environment's registration, and the names come from the environment's
// own project, apps and domains. A worker has no route and adds none. An environment without
// a delivery record is left as it is, and its custom domains are not read.
func (d *DeliveryRegistration) AuthorizeAppRoutes(ctx context.Context, tenantID, project, envName string, apps []ports.DeployedApp) error {
	if d.BaseDomain == "" {
		return fmt.Errorf("environment %s/%s: no base domain to name the apps' hosts under", project, envName)
	}
	input := manifests.RenderInput{TenantID: tenantID, ProjectID: project, Environment: envName,
		BaseDomain: d.BaseDomain, CustomDomainTLSAtEdge: d.CustomDomainTLSAtEdge}
	for _, app := range apps {
		input.Apps = append(input.Apps, manifests.AppManifestInput{Name: app.Name, Type: app.Type})
	}
	auth, err := manifests.AuthorizationOf(input)
	if err != nil {
		return fmt.Errorf("environment %s/%s: %w", project, envName, err)
	}
	if len(auth.Hosts) == 0 && len(auth.Secrets) == 0 {
		return nil
	}
	delivered, err := d.Entries.AuthorizeDeliveryRoutes(ctx, tenantID, project, envName, auth.Hosts, auth.Secrets)
	if err != nil {
		return fmt.Errorf("environment %s/%s: authorize the apps' routes: %w", project, envName, err)
	}
	if !delivered {
		return nil
	}
	withDomains, found, err := d.withCustomDomains(ctx, input)
	if err != nil {
		return fmt.Errorf("environment %s/%s: %w", project, envName, err)
	}
	if !found {
		return nil
	}
	if auth, err = manifests.AuthorizationOf(withDomains); err != nil {
		return fmt.Errorf("environment %s/%s: %w", project, envName, err)
	}
	if _, err := d.Entries.AuthorizeDeliveryRoutes(ctx, tenantID, project, envName, auth.Hosts, auth.Secrets); err != nil {
		return fmt.Errorf("environment %s/%s: authorize the apps' custom domains: %w", project, envName, err)
	}
	return nil
}

// withCustomDomains is input with each app's custom domains as the renderer receives them
// (deploycontracts.BuildManifestApps), and whether any app has one. AuthorizationOf leaves
// out the domains of an app it gives no route.
func (d *DeliveryRegistration) withCustomDomains(ctx context.Context, input manifests.RenderInput) (manifests.RenderInput, bool, error) {
	if d.Domains == nil {
		return input, false, errors.New("no domain store to read the apps' custom domains from")
	}
	found := false
	input.Apps = append([]manifests.AppManifestInput(nil), input.Apps...)
	for i := range input.Apps {
		app := &input.Apps[i]
		domains, err := d.Domains.ListActiveByApp(ctx, input.TenantID, input.ProjectID, app.Name, input.Environment)
		if err != nil {
			return input, false, fmt.Errorf("read the custom domains of app %s: %w", app.Name, err)
		}
		for _, domain := range domains {
			app.CustomDomains = append(app.CustomDomains, manifests.CustomDomainInput{
				Domain: domain.Domain, ID: domain.ID, CFManaged: domain.IsCFManaged(),
			})
			found = true
		}
	}
	return input, found, nil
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
