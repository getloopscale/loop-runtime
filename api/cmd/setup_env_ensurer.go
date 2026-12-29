// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/environments"
	"github.com/getloopscale/loop-runtime/api/internal/environments/environmentsadapter"
	"github.com/getloopscale/loop-runtime/api/internal/k8s"
	"github.com/getloopscale/loop-runtime/api/internal/k8s/tenancy"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// newEnvironmentEnsurer builds the one EnvironmentEnsurer that deploy
// (--env <new>), project creation (the production env, ADR D4) and promote
// (--to <new>, #158) share, so a first use of a (project, env) tuple creates
// the Environment CR, namespace and ArgoCD App on every path. Nil when there
// is no Tenant CR manager.
func newEnvironmentEnsurer(cfg config.Config, k8sDeps *K8sDeps, creator *environments.DeliveryRegistration, logger *slog.Logger) *environments.EnvironmentEnsurer {
	if k8sDeps == nil || k8sDeps.TenantCRMgr == nil || creator == nil {
		return nil
	}
	mgr := k8sDeps.TenantCRMgr
	lister, adder := environments.NewEnvManagerAdapter(creator.AddEnvironment,
		func(ctx context.Context, tenantID, project, envName string) (any, error) {
			envs, err := mgr.ListEnvironments(ctx, tenantID)
			if err != nil {
				return nil, err
			}
			return environmentDetail(envs, project, envName), nil
		})
	ensurer := &environments.EnvironmentEnsurer{Lister: lister, Adder: adder, Logger: logger}
	// The readiness poll (Environment CR status.phase == Active) costs 2-30s
	// per deploy, so it is opt-in.
	if cfg.EnvReadinessChecker {
		if mgmtDynamic := buildMgmtDynamicClient(cfg, logger); mgmtDynamic != nil {
			ensurer.ReadinessChecker = environmentsadapter.NewEnvironmentCRReader(mgmtDynamic, "loop-runtime-system")
			logger.Info("env readiness checker wired: EnsureEnvironment polls Environment CR status.phase")
		}
	}
	return ensurer
}

// environmentDetail is the lister's "present" value for a (project, env)
// tuple, or an untyped nil when absent: a nil *EnvironmentEntry inside `any`
// would read as present, and the tuple would never be added.
func environmentDetail(envs []ports.EnvironmentEntry, project, envName string) any {
	if entry := ports.FindEnvironment(envs, project, envName); entry != nil {
		return entry
	}
	return nil
}

// newEnvironmentCreator builds the one environment create path the environment routes and
// the ensurer share: in a cell that delivers by operator it registers the environment in the
// delivery outbox and writes its delivery record (environments.DeliveryRegistration). The
// outbox runs on the request pool, under the tenant's scope; the plan caps on the
// cross-tenant pool, as every plan gate; the custom domains on the request pool. Without a
// database, registrar, plans and domains are nil and an environment of such a cell is refused. Nil when there is no Tenant CR manager.
func newEnvironmentCreator(cfg config.Config, k8sDeps *K8sDeps, cells environments.CellDeliveryReader, request *db.PgxAdapter, plans environments.PlanLimitReader) *environments.DeliveryRegistration {
	if k8sDeps == nil || k8sDeps.TenantCRMgr == nil {
		return nil
	}
	creator := &environments.DeliveryRegistration{
		Entries: k8sDeps.TenantCRMgr, Tenants: k8sDeps.TenantCRMgr, Cells: cells,
		BaseDomain: cfg.BaseDomain, LeanResources: cfg.LeanResources,
		CustomDomainTLSAtEdge: cfg.CustomDomainTLSAtEdge(),
	}
	if request != nil && plans != nil {
		creator.Registrar = &store.PostgresDeliveryOutbox{DB: request}
		creator.Plans = plans
	}
	if request != nil {
		// The custom domains the renderer routes, read on the request pool as the build's
		// render reads them (deploycontracts.BuildManifestApps).
		creator.Domains = &store.PostgresDomainStore{DB: request}
	}
	return creator
}

// deliveryAwareEnvironments is the Tenant CR manager the environment routes use, with
// environment creation going through the delivery registration.
type deliveryAwareEnvironments struct {
	*tenancy.TenantCRManager
	creator *environments.DeliveryRegistration
}

func (e deliveryAwareEnvironments) AddEnvironment(ctx context.Context, tenantID, project, envName string) error {
	if err := e.addEnvironmentRequiresACreator(); err != nil {
		return err
	}
	return e.creator.AddEnvironment(ctx, tenantID, project, envName)
}

func (e deliveryAwareEnvironments) addEnvironmentRequiresACreator() error {
	if e.creator == nil {
		return errors.New("environments: no environment creator is wired")
	}
	return nil
}

// newCellDeliveryReader reads how a cell delivers from its ClusterCredentials, on the
// management cluster the Tenant CRs are on.
func newCellDeliveryReader(cfg config.Config) (environments.CellDeliveryReader, error) {
	restConfig, err := k8s.RestConfig(cfg.MgmtKubeconfig, cfg.MgmtKubeContext)
	if err != nil {
		return nil, fmt.Errorf("cell deliveries: %w", err)
	}
	cells, err := placement.NewK8sCellStore(restConfig, "loop-runtime-system")
	if err != nil {
		return nil, fmt.Errorf("cell deliveries: %w", err)
	}
	return cells, nil
}
