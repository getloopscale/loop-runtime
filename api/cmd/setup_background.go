// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/backgroundloops"
	"github.com/getloopscale/loop-runtime/api/internal/builds"
	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/domains/cfzone"
	"github.com/getloopscale/loop-runtime/api/internal/domains/domainsadapter"
	"github.com/getloopscale/loop-runtime/api/internal/domains/domainshttp"
	"github.com/getloopscale/loop-runtime/api/internal/environments"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/registrycleanup"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
	"github.com/getloopscale/loop-runtime/api/internal/tenantregistry"
	"github.com/getloopscale/loop-runtime/api/internal/tenants"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// setupCellRouter creates the DynamicRouter — the ONE router used in
// production. There is no single-cell mode, no PassthroughRouter, no
// StaticRouter fallback. If ClusterCredential discovery returns 0 cells
// the API fails fast on boot — there is nowhere to route requests.
//
// CHG-2026-04-30-DELETE-SINGLE-CELL: removed cfg.SingleCell + cfg.DynamicRouter
// toggles. Single-cell is the degenerate case of multi-cell with 1 CC
// discovered. N CCs = router distributes; pre-release governance:
// no feature flags, no rollback paths.
func setupCellRouter(
	cfg config.Config,
	shutdownCtx context.Context,
	bgWg *sync.WaitGroup,
	logger *slog.Logger,
) placement.Router {
	k8sCellStore, k8sErr := placement.NewK8sCellStore(nil, "loop-runtime-system")
	if k8sErr != nil {
		logger.Error("cell router: K8sCellStore init failed — fatal, no fallback by design",
			"error", k8sErr)
		os.Exit(1)
	}
	dynRouter := placement.NewDynamicRouter(k8sCellStore, 60*time.Second, logger)
	cells, loadErr := k8sCellStore.LoadCells(context.Background())
	if loadErr != nil {
		logger.Error("cell router: initial cell load failed — fatal, no fallback by design",
			"error", loadErr)
		os.Exit(1)
	}
	if err := cellBootRefusal(len(cells)); err != nil {
		logger.Error("cell router: fatal, no fallback by design", "error", err)
		os.Exit(1)
	}
	bgWg.Add(1)
	go func() {
		defer bgWg.Done()
		dynRouter.Start(shutdownCtx)
	}()
	logger.Info("cell router: DynamicRouter active", "cells_discovered", len(cells))
	return dynRouter
}

// bootsCellRouter reports whether the API looks for cells at boot: every install but one
// started with LOOP_RUNTIME_DELIVERY_PLANE=none (#1912), which has no cell to look for.
func bootsCellRouter(cfg config.Config) bool {
	return cfg.HasDeliveryPlane()
}

// cellBootRefusal refuses to boot an install with cells that discovered none: there is
// nowhere to place a tenant or deliver a release.
func cellBootRefusal(discovered int) error {
	if discovered > 0 {
		return nil
	}
	return fmt.Errorf("0 ClusterCredentials discovered: create at least one ClusterCredential CR with "+
		"status.connected=true in loop-runtime-system, or start an install that has no build cluster "+
		"and no cell with %s=none", config.DeliveryPlaneEnv)
}

// startHousekeepingLoops runs, under the background loops lease, the loops an install
// without a delivery plane keeps (backgroundloops.BuildHousekeeping).
func startHousekeepingLoops(ctx context.Context, bgWg *sync.WaitGroup, bgAdapter *db.PgxAdapter, stores *StoreDeps, logger *slog.Logger) {
	loops := backgroundloops.BuildHousekeeping(backgroundloops.Deps{
		WorkerPool: bgAdapter, EventStore: stores.PgEventStore,
		// No projects and no Tenant objects without a delivery plane: a deleted team goes
		// straight to the purge (#874).
		TenantProjectDeletions: tenants.NoDeliveryPlane{}, TenantObjects: tenants.NoDeliveryPlane{},
	}, logger)
	bgWg.Add(len(loops))
	for _, loop := range loops {
		go func() {
			defer bgWg.Done()
			loop.Start(ctx)
		}()
	}
	logger.Info("background loops: housekeeping only, the install has no delivery plane", "loops", len(loops))
}

// customDomainValidator refuses custom domains under the console's domain and under the
// zones tenant apps and previews are published in, which may be another registrable domain.
func customDomainValidator(cfg config.Config) *ports.Validator {
	return ports.NewValidator(cfg.BaseDomain, ports.PlatformZones(cfg.PublicDomain, cfg.PreviewPublicDomain))
}

// setupDomains creates the custom-domain HTTP handler and the Cloudflare zone
// client. The provisioner and health checker are background loops and are
// built by backgroundloops.Build with the rest of the loop graph.
func setupDomains(stores *StoreDeps, cfg config.Config, logger *slog.Logger) (*domainshttp.DomainHandler, *cfzone.Client) {
	domainHandler := domainshttp.NewDomainHandler(stores.DomainStore, &domainsadapter.DNSTXTVerifier{Authoritative: domainsadapter.AuthoritativeTXT},
		customDomainValidator(cfg), backgroundloops.CNAMETarget(cfg))

	cfZoneClient := cfzone.NewClient(cfg.CFAccountID, cfg.CFAPIToken)
	if cfg.CFZoneManagement && cfZoneClient != nil {
		logger.Info("custom domains: CF Zone Management enabled (v2)")
		domainHandler.WithCFZone(&domainsadapter.CFZoneAdapter{Client: cfZoneClient})
	} else {
		logger.Info("custom domains: TXT verification mode (v1)")
	}
	return domainHandler, cfZoneClient
}

// setupReadinessSource builds the data-plane readiness poller's Prometheus
// source when LOOP_RUNTIME_DATA_PLANE_POLLER_ENABLED is on, and refuses to start on a
// source it cannot build: a poller silently absent leaves every dashboard
// badge "Unknown" with no error anywhere.
func setupReadinessSource(cfg config.Config, logger *slog.Logger) environments.ReplicasReadySource {
	source, err := backgroundloops.NewReadinessSource(cfg)
	if err != nil {
		logger.Error("refusing to start", "error", err)
		os.Exit(1)
	}
	if source != nil {
		logger.Info("data-plane readiness poller enabled", "interval", cfg.DataPlanePollerInterval)
	}
	return source
}

// setupImageSizeCap builds the size cap the build loop holds each pushed image
// to (#681), and refuses to start without it when the tenant registry is ECR:
// a build loop without the cap would release images of any size.
func setupImageSizeCap(cfg config.Config, tenantRegistry *tenantregistry.AWS, bgAdapter *db.PgxAdapter, logger *slog.Logger) builds.ImageSizeCap {
	sizeCap, err := backgroundloops.NewImageSizeCap(cfg, tenantRegistry, bgAdapter, logger)
	if err != nil {
		logger.Error("refusing to start", "error", err)
		os.Exit(1)
	}
	return sizeCap
}

// setupTenantRepositories builds the deleter of tenant image repositories, and refuses to
// start without it when the tenant registry is ECR: deleted projects would keep their
// images (#1018).
func setupTenantRepositories(cfg config.Config, tenantRegistry *tenantregistry.AWS, logger *slog.Logger) registrycleanup.Repositories {
	repositories, err := backgroundloops.NewTenantRepositories(cfg, tenantRegistry)
	if err != nil {
		logger.Error("refusing to start", "error", err)
		os.Exit(1)
	}
	return repositories
}

// startLeaderLoops starts the background loop graph (backgroundloops.Build)
// over the BACKGROUND pool, each loop bound to ctx: they stop when the
// election cancels it (lease fenced or shutdown). `bgAdapter` and `stores`
// MUST come from the background pool (loop_runtime_worker); see backgroundloops.Deps.
func startLeaderLoops(
	ctx context.Context,
	bgWg *sync.WaitGroup,
	bgAdapter *db.PgxAdapter,
	stores *StoreDeps,
	workflows *WorkflowDeps,
	orchDeps *OrchestratorDeps,
	k8sDeps *K8sDeps,
	cellRouter placement.Router,
	cfZoneClient *cfzone.Client,
	readinessSource environments.ReplicasReadySource,
	imageSizeCap builds.ImageSizeCap,
	capacity *placement.RoundRobinEngine,
	cfg config.Config,
	logger *slog.Logger,
) {
	deps := backgroundloops.Deps{
		WorkerPool:      bgAdapter,
		BuildStore:      stores.BuildStore,
		ReleaseStore:    stores.ReleaseStore,
		EnvTargetStore:  stores.EnvTargetStore,
		EventStore:      stores.PgEventStore,
		Locker:          stores.Locker,
		DomainStore:     stores.DomainStore,
		CellStore:       stores.CellStore,
		AppCR:           k8sDeps.AppCRMgr,
		Workflow:        workflows.WorkflowSubmitter,
		Sync:            workflows.SyncClient,
		GitOps:          workflows.GitOpsPusher,
		Orchestrator:    orchDeps.Orchestrator,
		CFZone:          cfZoneClient,
		ReadinessSource: readinessSource,
		ImageSizeCap:    imageSizeCap,
	}
	if orchDeps != nil {
		deps.ProjectDeleter = orchDeps.ProjectDeleter
		deps.TenantProjectDeletions = orchDeps.ProjectDeletions
		if k8sDeps.TenantCRMgr != nil {
			deps.TenantObjects = k8sDeps.TenantCRMgr
		}
		deps.TenantRepositories = orchDeps.TenantRepositories
		withSBOMReconciler(cfg, &deps, orchDeps.BuildRegistry, logger)
	}
	if capacity != nil {
		deps.Capacity = capacity
	}
	if stores.ObjUploader != nil {
		remover, ok := stores.ObjUploader.(sourcearchive.ObjectLister)
		if !ok {
			logger.Error("the object store cannot list and remove objects; source archives will not be collected", "type", fmt.Sprintf("%T", stores.ObjUploader))
		} else {
			deps.SourceObjects, deps.SourceBucket = remover, cfg.SourceBucket
		}
	}
	if lister, ok := cellRouter.(deploycontracts.CellLister); ok {
		deps.CellLister = lister
	}
	loops := backgroundloops.Build(cfg, deps, logger)
	bgWg.Add(len(loops))
	for _, loop := range loops {
		l := loop // capture for goroutine
		go func() {
			defer bgWg.Done()
			l.Start(ctx)
		}()
	}

	// Deploy timelines a restart left open are finished here, on the leader, so
	// one process looks for them however many replicas run.
	if stores.PgEventStore != nil {
		resumer := newTimelineResumer(stores.PgEventStore, logger)
		bgWg.Add(1)
		go func() {
			defer bgWg.Done()
			resumer.Start(ctx)
		}()
	}
}

// waitForBackgroundGoroutines waits up to 30s for background goroutines to stop.
func waitForBackgroundGoroutines(bgWg *sync.WaitGroup, logger *slog.Logger) {
	waitDone := make(chan struct{})
	go func() {
		bgWg.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
		logger.Info("all background goroutines stopped")
	case <-time.After(30 * time.Second):
		logger.Warn("background goroutines did not stop within 30s, proceeding with shutdown")
	}
}

// setupTenantRegistry opens the ECR tenant registry clients the whole API shares (nil when the
// tenant registry is not ECR), and refuses to start when it cannot: builds, image checks and
// cleanup all depend on them.
func setupTenantRegistry(ctx context.Context, cfg config.Config, logger *slog.Logger) *tenantregistry.AWS {
	clients, err := backgroundloops.NewTenantRegistry(ctx, cfg)
	if err != nil {
		logger.Error("refusing to start", "error", err)
		os.Exit(1)
	}
	return clients
}

// withSBOMReconciler runs the SBOM reconciler of this API. Builds complete without an SBOM
// and leave it pending for the reconciler, so an API that cannot run it refuses to start.
func withSBOMReconciler(cfg config.Config, deps *backgroundloops.Deps, credentials builds.BuildRegistry, logger *slog.Logger) {
	registry, err := naming.ParseTenantRegistry(cfg.RegistryURL)
	if err != nil {
		logger.Error("the SBOM reconciler cannot name tenant images", "error", err)
		os.Exit(1)
	}
	scans, err := backgroundloops.NewSBOMScans(cfg)
	if err != nil {
		logger.Error("the SBOM reconciler cannot start", "error", err)
		os.Exit(1)
	}
	if credentials == nil {
		logger.Error("the SBOM reconciler has no build registry for tenant credentials")
		os.Exit(1)
	}
	deps.SBOMScans, deps.SBOMCredentials, deps.SBOMRegistry = scans, credentials, registry
}
