// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/getloopscale/loop-runtime/api/internal/backgroundloops"
	"github.com/getloopscale/loop-runtime/api/internal/builds"
	"github.com/getloopscale/loop-runtime/api/internal/builds/buildsadapter"
	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/domains/cfzone"
	"github.com/getloopscale/loop-runtime/api/internal/k8s/tenancy"
	"github.com/getloopscale/loop-runtime/api/internal/k8s/workload"
	"github.com/getloopscale/loop-runtime/api/internal/lock"
	"github.com/getloopscale/loop-runtime/api/internal/release"
)

// setupServices builds the stores and cluster clients the controller needs and
// returns the background loop graph from backgroundloops.Build — the same
// graph, built by the same constructors, that the API runs when it holds the
// loops lease. A client that cannot be built (workflow submitter, tenant CR
// manager) is returned as an error for main to report and exit on.
func setupServices(cfg config.Config, dbAdapter *db.PgxAdapter, logger *slog.Logger) ([]backgroundloops.Loop, error) {
	buildStore := store.NewBuildStoreSqlc(dbAdapter)
	pgEventStore := store.NewPostgresEventStore(dbAdapter, dbAdapter)
	releaseStore := store.NewReleaseStoreSqlc(dbAdapter)
	envTargetStore := store.NewPostgresEnvironmentTargetStore(dbAdapter, dbAdapter)
	domainStore := &store.PostgresDomainStore{DB: dbAdapter}
	locker := &lock.PoolEnvironmentLocker{Pool: dbAdapter.Pool}

	workflowSubmitter, err := backgroundloops.NewWorkflowSubmitter(cfg, logger)
	if err != nil {
		return nil, err
	}
	syncClient, _, err := backgroundloops.NewSyncClient(cfg, nil, logger)
	if err != nil {
		return nil, err
	}
	gitopsPusher := backgroundloops.NewGitOpsPusher(cfg)

	tenantCRMgr, err := tenancy.NewTenantCRManager(cfg.MgmtKubeconfig, cfg.MgmtKubeContext, cfg.MaxConcurrentBuildsPerTenant)
	if err != nil {
		return nil, fmt.Errorf("tenant CR manager: %w", err)
	}
	appCRMgr := &buildsadapter.ApplicationCRAdapter{Mgr: workload.NewApplicationCRManager(tenantCRMgr.Client, "")}

	// This orchestrator's project store is DELIBERATELY left without a
	// ProjectCapChecker (M5, #106): the controller's orchestrator is used only
	// by the build-reconcile loop (OnBuildCompleted / FindReleaseForBuild /
	// RetryReleaseActivation) and never creates a project, so the per-Account
	// cap does not apply. The cap is wired on the API's orchestrator
	// (cmd/setup_orchestrator.go). If the controller ever submits builds,
	// wire SetProjectCapChecker here too.
	// The controller activates builds through the reconcile loop, so it needs
	// the same container delivery the API server wires; it used to receive it
	// implicitly from a fallback inside NewBuildOrchestrator.
	gitOpsDelivery := release.NewContainerDeliveryActivator(release.ContainerDeliveryDeps{
		ReleaseStore:      releaseStore,
		EnvTargetStore:    envTargetStore,
		EventStore:        pgEventStore,
		Sync:              syncClient,
		Locker:            locker,
		GitOps:            gitopsPusher,
		ArgocdSyncTimeout: cfg.ArgocdSyncTimeout,
		DeployEventStore:  store.NewDeployEventStoreSqlc(), // J-16 slice 3: deploy.succeeded outbox
		// No Secrets: this binary has no client for a runtime cluster, so a
		// deploy it activates does not wait for its secrets to reach the
		// cluster (#119). The API server's delivery does.
	})
	// As in the API server: an environment registered for delivery deploys through the
	// outbox, any other through GitOps.
	delivery := &release.DeliveryRouter{
		Operator: release.NewOperatorDeploy(release.OperatorDeployDeps{
			Reader:   dbAdapter,
			Outbox:   &store.PostgresDeliveryOutbox{DB: dbAdapter},
			Pool:     dbAdapter.Pool,
			Releases: releaseStore,
		}),
		GitOps: gitOpsDelivery,
	}

	orch := builds.NewBuildOrchestrator(orchestratorDeps(cfg, builds.BuildOrchestratorDeps{
		Sources:        &store.PostgresSourceArchiveStore{DB: dbAdapter},
		BuildStore:     buildStore,
		ReleaseStore:   releaseStore,
		EnvTargetStore: envTargetStore,
		ProjectStore:   &store.PostgresProjectStore{DB: dbAdapter},
		EventStore:     pgEventStore,
		Workflow:       workflowSubmitter,
		Sync:           syncClient,
		Locker:         locker,
		GitOps:         gitopsPusher,
		Delivery:       delivery,
	}))

	deps := backgroundloops.Deps{
		WorkerPool:     dbAdapter,
		BuildStore:     buildStore,
		ReleaseStore:   releaseStore,
		EnvTargetStore: envTargetStore,
		EventStore:     pgEventStore,
		Locker:         locker,
		DomainStore:    domainStore,
		CellStore:      &store.PostgresCellStore{DB: dbAdapter},
		AppCR:          appCRMgr,
		Workflow:       workflowSubmitter,
		Sync:           syncClient,
		GitOps:         gitopsPusher,
		Orchestrator:   orch,
		CellID:         cellID(cfg),
	}
	// Same rule as the API: the domain provisioner uses Cloudflare zone
	// management only when it is enabled AND credentials are configured.
	if cfg.CFZoneManagement {
		deps.CFZone = cfzone.NewClient(cfg.CFAccountID, cfg.CFAPIToken)
	}
	readinessSource, err := backgroundloops.NewReadinessSource(cfg)
	if err != nil {
		return nil, err
	}
	deps.ReadinessSource = readinessSource
	// The controller's only consumer of the tenant registry; it still opens the clients once.
	tenantRegistry, err := backgroundloops.NewTenantRegistry(context.Background(), cfg)
	if err != nil {
		return nil, err
	}
	imageSizeCap, err := backgroundloops.NewImageSizeCap(cfg, tenantRegistry, dbAdapter, logger)
	if err != nil {
		return nil, err
	}
	deps.ImageSizeCap = imageSizeCap
	if err := withSourceCollection(cfg, &deps); err != nil {
		return nil, err
	}
	return backgroundloops.Build(cfg, deps, logger), nil
}

// startBackgroundLoops launches every loop as a goroutine tracked by wg. Each
// loop runs until shutdownCtx is cancelled.
func startBackgroundLoops(shutdownCtx context.Context, wg *sync.WaitGroup, loops []backgroundloops.Loop, logger *slog.Logger) {
	wg.Add(len(loops))
	for _, loop := range loops {
		l := loop
		logger.Info("starting background loop", "loop", l.Name)
		go func() {
			defer wg.Done()
			l.Start(shutdownCtx)
		}()
	}
}

// orchestratorDeps completes parts with every dependency the build orchestrator takes from
// the configuration. A field of builds.BuildOrchestratorDeps that comes from the
// configuration is set here and nowhere else, so the wiring test sees each one.
func orchestratorDeps(cfg config.Config, parts builds.BuildOrchestratorDeps) builds.BuildOrchestratorDeps {
	parts.RegistryURL = cfg.RegistryURL
	parts.ArgocdSyncTimeout = cfg.ArgocdSyncTimeout
	// Without it a deploy refuses scale to zero, which the scale request accepts (#1229).
	parts.KEDAEnabled = cfg.KEDAEnabled
	// The deploy checks the ScaledObject name of the apps the release renders one for (#1214).
	parts.ProgressiveDelivery = cfg.ProgressiveDelivery
	return parts
}
