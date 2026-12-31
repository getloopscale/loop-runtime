// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package backgroundloops

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/audit"
	"github.com/getloopscale/loop-runtime/api/internal/builds"
	"github.com/getloopscale/loop-runtime/api/internal/builds/argo"
	"github.com/getloopscale/loop-runtime/api/internal/builds/imagecheck"
	"github.com/getloopscale/loop-runtime/api/internal/builds/sbom"
	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deliverydecision"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/domains"
	"github.com/getloopscale/loop-runtime/api/internal/domains/cfzone"
	"github.com/getloopscale/loop-runtime/api/internal/domains/domainsadapter"
	"github.com/getloopscale/loop-runtime/api/internal/domains/domainwork"
	"github.com/getloopscale/loop-runtime/api/internal/environments"
	"github.com/getloopscale/loop-runtime/api/internal/environments/environmentsadapter"
	"github.com/getloopscale/loop-runtime/api/internal/gitops"
	"github.com/getloopscale/loop-runtime/api/internal/lock"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/middleware/policy"
	"github.com/getloopscale/loop-runtime/api/internal/orchestrationbreaker"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	"github.com/getloopscale/loop-runtime/api/internal/projects"
	"github.com/getloopscale/loop-runtime/api/internal/registrycleanup"
	"github.com/getloopscale/loop-runtime/api/internal/release"
	"github.com/getloopscale/loop-runtime/api/internal/scaling"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
	"github.com/getloopscale/loop-runtime/api/internal/sse"
	"github.com/getloopscale/loop-runtime/api/internal/tenantregistry"
	"github.com/getloopscale/loop-runtime/api/internal/tenants"
	"github.com/getloopscale/loop-runtime/pkg/enforcement"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// Loop is one named background loop; Start blocks until ctx is done.
type Loop struct {
	Name  string
	Start func(context.Context)
}

// Deps is everything the loop graph needs. Every store MUST be built on the
// BACKGROUND pool (loop_runtime_worker): each loop sweeps across tenants, and over the
// request pool (RLS-scoped to one tenant) every sweep reads and deletes
// nothing, with no error.
type Deps struct {
	WorkerPool     *db.PgxAdapter
	BuildStore     db.BuildStore
	ReleaseStore   db.ReleaseStore
	EnvTargetStore *store.PostgresEnvironmentTargetStore
	EventStore     *store.PostgresEventStore
	Locker         *lock.PoolEnvironmentLocker
	DomainStore    *store.PostgresDomainStore
	CellStore      *store.PostgresCellStore
	AppCR          builds.ApplicationCREnsurer
	Workflow       *orchestrationbreaker.CircuitBreakerWorkflowSubmitter
	Sync           *orchestrationbreaker.CircuitBreakerSyncClient
	GitOps         *gitops.GiteaGitOpsPusher
	Orchestrator   *builds.BuildOrchestrator

	// Optional. A nil CellLister leaves the reconcile loop unfiltered by
	// cell and skips the orphan detector; a nil CFZone leaves the domain
	// provisioner on TXT verification.
	//
	// There is deliberately no KV reconciler and no Cloudflare zone
	// reconciler: platform.KVReconciler needs a KVRoutingSource and
	// domain.DomainCFReconciler a CFZoneReconcilerStore, and no production
	// type implements either. The API used to type-assert its stores to
	// them, the assertions always failed, and neither loop has ever run.
	CellLister deploycontracts.CellLister
	CFZone     *cfzone.Client

	// ReadinessSource observes the data plane for the readiness poller that
	// feeds the dashboard's project badge. Optional: nil (the default, and
	// what LOOP_RUNTIME_DATA_PLANE_POLLER_ENABLED=false wires) runs no poller.
	ReadinessSource environments.ReplicasReadySource

	// ImageSizeCap holds each image a build pushed to the size cap of the
	// tenant's plan before the release (#681). Required when the tenant
	// registry is ECR: NewImageSizeCap builds it, and Build refuses to run
	// the build loop without it.
	ImageSizeCap builds.ImageSizeCap
	// Capacity admits each release against the tenant's cell before it is
	// written to GitOps (#1027). Nil releases unmeasured.
	Capacity builds.CapacityAdmitter

	// ProjectDeleter carries out the project deletions the API recorded (#1011). Unlike
	// the stores above it is built on the REQUEST pool: the worker runs each deletion under
	// its tenant's scope, as the DELETE that asked for it would have. Nil runs no worker.
	ProjectDeleter projects.Deleter

	// TenantProjectDeletions and TenantObjects let the tenant deletion worker (#874) open
	// the deletions of a deleted tenant's projects and delete its Tenant object. The worker
	// runs only with both; with a delivery plane, also only with the project deletion worker
	// that carries those deletions out. An install without one passes
	// tenants.NoDeliveryPlane for both.
	TenantProjectDeletions tenants.ProjectDeletions
	TenantObjects          tenants.TenantObject

	// TenantRepositories deletes tenant image repositories (#1018); nil when the tenant
	// registry is not ECR, which runs no registry cleanup.
	TenantRepositories registrycleanup.Repositories

	// SourceObjects removes the source archives the collector deletes from
	// SourceBucket. Nil runs no collector, which is right only where no source
	// archive is ever stored.
	SourceObjects sourcearchive.ObjectLister
	SourceBucket  string

	// SBOMScans and SBOMCredentials run the SBOM reconciler, which makes the SBOM of every
	// release image after its build completed. Nil runs none, and release rows stay pending:
	// the API wires both, the controller neither, so a cell's controller never scans.
	SBOMScans       sbom.Scans
	SBOMCredentials sbom.Credentials
	// SBOMRegistry names each tenant image's repository (LOOP_RUNTIME_REGISTRY_URL).
	SBOMRegistry naming.TenantRegistry

	// CellID scopes the build/release loops to one cell (the controller's
	// LOOP_RUNTIME_CELL_ID). Empty means every cell, and no per-cell concurrency cap.
	CellID string
}

// Build returns the full loop graph. Both binaries call it; neither wires a
// loop by hand.
func Build(cfg config.Config, d Deps, logger *slog.Logger) []Loop {
	reconcile := newReconcileLoop(cfg, d, logger)
	provisioner := newDomainProvisioner(cfg, d, logger)
	loops := []Loop{
		{"build-reconcile", reconcile.Start},
		{"build-reaper", newBuildReaper(cfg, d, reconcile, logger).Start},
		{"release-reaper", newReleaseReaper(cfg, d, logger).Start},
		{"release-convergence", newConvergenceLoop(cfg, d, logger).Start},
		idempotencyCleaner(d, logger),
		eventPruner(d, logger),
		{"cell-metrics", placement.NewCellMetricsCollector(d.CellStore, logger, 60*time.Second).Start},
		{"build-gc", builds.NewBuildGC(&store.PostgresBuildGCStore{DB: d.WorkerPool}, logger, time.Hour, 30*24*time.Hour, 10).Start},
		auditLogPruner(d, logger),
		{"domain-provisioner", provisioner.Start},
		{"domain-health-checker", newDomainHealthChecker(cfg, d, logger).Start},
	}
	// A domain the API marks verified or removing, in this process or another, wakes the
	// provisioner instead of waiting for its next scan (#1352). The listener holds one
	// connection of its own, outside the pool's count, for as long as it listens.
	if d.WorkerPool != nil && d.WorkerPool.Pool != nil {
		loops = append(loops, Loop{"domain-work-listener",
			domainwork.NewWorkListener(d.WorkerPool.Pool, provisioner.Wake, logger).Start})
		// The decision that ends each delivery operation (#1094): the outbox decides only on
		// the worker pool itself, in transactions of its own. The worker renders each starting
		// operation (a scale, a pause, a resume, or a deploy whose configuration moved) with
		// the operator's render, which is why every request role's outbox sets
		// RendersStartingOperations (RequestOutbox).
		// An activation points the environment target at its release and writes deploy.live
		// and deploy.completed in the decision's transaction, and queues its metrics and
		// callback for the effects consumer (#1664).
		effects := &store.PostgresDeliveryActivationEffects{DB: d.WorkerPool}
		loops = append(loops, Loop{"delivery-decision", newDecisionWorker(cfg, d, effects, logger).Start})
		loops = append(loops, Loop{"delivery-activation-effects",
			(&release.DeliveryActivationEffects{Queue: effects, Logger: logger}).Start})
		// A rollback through the outbox ends in the database, where no Go code counts it
		// (#1727): the counter counts each one once its record closed.
		loops = append(loops, Loop{"delivery-rollback-counter", (&deliverydecision.RollbackCounter{
			Store: &store.PostgresDeliveryOutbox{DB: d.WorkerPool}, Logger: logger,
		}).Start})
	}
	if d.SourceObjects != nil {
		collector := &sourcearchive.Collector{
			Store: &store.PostgresSourceArchiveStore{DB: d.WorkerPool}, Objects: d.SourceObjects,
			Bucket: d.SourceBucket, Logger: logger,
		}
		loops = append(loops, Loop{"source-archive-collector", collector.Start})
		reconciler := &sourcearchive.Reconciler{
			Store: &store.PostgresSourceArchiveStore{DB: d.WorkerPool}, Objects: d.SourceObjects,
			Bucket: d.SourceBucket, Logger: logger, Metrics: metrics.SourceReconcile{},
		}
		loops = append(loops, Loop{"source-archive-reconciler", reconciler.Start})
	}
	if d.CellLister != nil {
		loops = append(loops, Loop{"orphan-detector", placement.NewOrphanDetector(d.CellLister, d.CellStore, logger, 60*time.Second).Start})
	}
	// The scales that waited for a running ArgoCD operation (#686). Without a
	// sync client nothing could have queued one.
	if d.Sync != nil {
		loops = append(loops, Loop{"scale-sync", (&scaling.ScaleSyncLoop{
			Queue: &store.PostgresScaleSyncQueue{DB: d.WorkerPool}, Sync: d.Sync, Logger: logger,
		}).Start})
	}
	if d.ProjectDeleter != nil {
		loops = append(loops, Loop{"project-deletion", (&projects.DeletionWorker{
			Queue: &store.PostgresProjectDeletionStore{DB: d.WorkerPool}, Deleter: d.ProjectDeleter, Logger: logger,
		}).Start})
	}
	if d.ProjectDeleter != nil {
		if l, ok := tenantDeletion(d, logger); ok {
			loops = append(loops, l)
		}
	}
	if d.TenantRepositories != nil {
		loops = append(loops, Loop{"registry-cleanup", (&registrycleanup.Loop{
			Queue:        &store.PostgresRegistryRepositoryQueue{DB: d.WorkerPool},
			Repositories: d.TenantRepositories, DryRun: cfg.RegistrySweepDryRun, Logger: logger,
		}).Start})
	}
	if d.SBOMScans != nil && d.SBOMCredentials != nil {
		loops = append(loops, Loop{"sbom-reconciler", newSBOMReconciler(cfg, d, logger).Start})
	}
	if d.ReadinessSource != nil {
		loops = append(loops, Loop{"data-plane-readiness-poller",
			environments.NewReadinessPoller(d.ReadinessSource, d.EnvTargetStore, cfg.DataPlanePollerInterval, logger).Start})
	}
	return loops
}

// BuildHousekeeping returns the loops an install without a delivery plane runs
// (LOOP_RUNTIME_DELIVERY_PLANE=none, #1912): none needs a cell, and each keeps a table every
// install writes bounded. Build runs the same three.
func BuildHousekeeping(d Deps, logger *slog.Logger) []Loop {
	loops := []Loop{idempotencyCleaner(d, logger), eventPruner(d, logger), auditLogPruner(d, logger)}
	if l, ok := tenantDeletion(d, logger); ok {
		loops = append(loops, l)
	}
	return loops
}

// tenantDeletion is the tenant deletion worker (#874), with the project deletions and the
// Tenant objects it needs; without either it is not run.
func tenantDeletion(d Deps, logger *slog.Logger) (Loop, bool) {
	if d.TenantProjectDeletions == nil || d.TenantObjects == nil {
		return Loop{}, false
	}
	return Loop{"tenant-deletion", (&tenants.DeletionWorker{
		Queue: &store.PostgresTenantDeletionQueue{DB: d.WorkerPool}, Projects: d.TenantProjectDeletions,
		Tenant: d.TenantObjects, Logger: logger,
	}).Start}, true
}

func idempotencyCleaner(d Deps, logger *slog.Logger) Loop {
	return Loop{"idempotency-cleaner", policy.NewIdempotencyCleaner(&store.PostgresIdempotencyStore{DB: d.WorkerPool}, logger, time.Hour).Start}
}

func eventPruner(d Deps, logger *slog.Logger) Loop {
	return Loop{"event-pruner", sse.NewEventPruner(d.EventStore, logger, 24*time.Hour, time.Hour).Start}
}

// auditLogPruner keeps the ADR-0047 audit_log retention (1 year); it prunes nightly at 02:00.
func auditLogPruner(d Deps, logger *slog.Logger) Loop {
	return Loop{"audit-log-pruner", audit.NewAuditLogPruner(&store.PostgresAuditLogPruneStore{Pool: d.WorkerPool.Pool}, audit.AuditLogPrunerOpts{Logger: logger}).Start}
}

func newReconcileLoop(cfg config.Config, d Deps, logger *slog.Logger) *builds.BuildReconcileLoop {
	loopCfg := builds.BuildReconcileLoopConfig{
		Interval:              cfg.ReconcileInterval,
		RegistryURL:           cfg.RegistryURL,
		BaseDomain:            cfg.BaseDomain,
		ClusterIssuer:         cfg.ClusterIssuer,
		CustomDomainTLSAtEdge: cfg.CustomDomainTLSAtEdge(),
		PrometheusAddress:     cfg.PrometheusAddress,
		ProgressiveDelivery:   cfg.ProgressiveDelivery,
		LeanResources:         cfg.LeanResources,
		CanaryPausePercent:    cfg.CanaryPausePercent,
		MaxBuildsPerTenant:    cfg.MaxConcurrentBuildsPerTenant,
		CellID:                d.CellID,
	}
	if d.CellID != "" {
		loopCfg.MaxConcurrent = cfg.MaxConcurrentBuildsPerCell
	}
	loop := builds.NewBuildReconcileLoop(d.BuildStore, d.Workflow, d.Orchestrator, d.Locker,
		d.DomainStore, d.AppCR, d.EventStore, logger, loopCfg)
	if d.CellLister != nil {
		loop.WithCellLister(d.CellLister)
	}
	// J-16: deploy.failed outbox emit on the reconcile-retry FAILED path.
	loop.WithDeployEventStore(store.NewDeployEventStoreSqlc())
	// The plan picks the canary steps and the pods' PriorityClass (#682). On the
	// background pool: plan lookups carry no tenant scope.
	loop.WithPlanLookup(store.NewPlanLimitsStore(d.WorkerPool, cfg.BillingStanding))
	// A READY release of the delivery outbox was asked for with its deploy; the loop
	// completes its build instead of waiting for a push that never comes.
	loop.WithDeliveredReleases(&store.PostgresDeliveryOutbox{DB: d.WorkerPool})
	if cfg.TenantRegistryECR && d.ImageSizeCap == nil {
		// A build loop without the cap would release images of any size.
		panic("backgroundloops: the tenant registry is ECR and Deps.ImageSizeCap is nil: build it with NewImageSizeCap")
	}
	if d.ImageSizeCap != nil {
		loop.WithImageSizeCap(d.ImageSizeCap)
	}
	if d.Capacity != nil {
		loop.WithCapacity(d.Capacity)
	}
	return loop
}

func newBuildReaper(cfg config.Config, d Deps, reconcile *builds.BuildReconcileLoop, logger *slog.Logger) *builds.BuildReaper {
	reaper := builds.NewBuildReaper(d.BuildStore, builds.NewStaleBuildChecker(&store.PostgresStaleScanner{DB: d.WorkerPool}),
		d.Locker, d.Workflow, d.EventStore, logger,
		builds.BuildReaperConfig{
			QueueTimeout:     cfg.BuildQueueTimeout,
			RunningTimeout:   cfg.BuildRunningTimeout,
			ReleasingTimeout: cfg.BuildReleasingTimeout,
			CancelTimeout:    cfg.BuildCancelTimeout,
			Interval:         cfg.BuildReaperInterval,
			CellID:           d.CellID,
		}, reconcile)
	// J-16: deploy.failed outbox emit on the reaper FAILED path.
	reaper.WithDeployEventStore(store.NewDeployEventStoreSqlc())
	return reaper
}

func newReleaseReaper(cfg config.Config, d Deps, logger *slog.Logger) *release.ReleaseReaper {
	return release.NewReleaseReaper(d.ReleaseStore, release.NewStaleReleaseChecker(&store.PostgresStaleScanner{DB: d.WorkerPool}),
		d.Locker, d.EventStore, logger,
		release.ReleaseReaperConfig{
			ReadyTimeout:   cfg.ReleaseReadyTimeout,
			PendingTimeout: cfg.ReleasePendingTimeout,
			Interval:       cfg.ReleaseReaperInterval,
			CellID:         d.CellID,
		})
}

func newConvergenceLoop(cfg config.Config, d Deps, logger *slog.Logger) *release.ReleaseConvergenceLoop {
	// PublicDomain (LOOP_RUNTIME_PUBLIC_DOMAIN) is preferred over BaseDomain for the
	// deploy.completed URL so it matches `loopscale status`.
	loop := release.NewReleaseConvergenceLoop(d.ReleaseStore, d.EnvTargetStore, d.Sync, d.Locker,
		d.EventStore, cfg.BaseDomain, cfg.PublicDomain, logger,
		release.ReleaseConvergenceLoopConfig{
			Interval:      10 * time.Second,
			SyncTimeout:   300 * time.Second,
			MaxConcurrent: 10,
			CellID:        d.CellID,
		})
	// J-16: deploy.succeeded outbox writer on the activation path.
	loop.WithDeployEventStore(store.NewDeployEventStoreSqlc())
	// A pending release that a newer deploy replaced is cancelled, not timed out.
	loop.WithLatestReleases(d.ReleaseStore)
	// A push of another project of the tenant moves the revision every
	// Application of the tenant syncs; the manifests at the release's path
	// tell whether the release is what runs (#447).
	if d.GitOps != nil {
		loop.WithManifestReader(d.GitOps)
	}
	// A release that times out names the probe that failed and what it got,
	// read from its pods' events through Argo CD (#428).
	if d.Sync != nil {
		loop.WithDiagnostics(d.Sync)
	}
	// The probed port and path are in the build's app specs (#428).
	if d.BuildStore != nil {
		loop.WithBuildApps(d.BuildStore)
	}
	return loop
}

// newDecisionWorker is the decision worker, with the operator's render: every request role's
// outbox leaves the render of a starting operation to it (RequestOutbox).
func newDecisionWorker(cfg config.Config, d Deps, effects *store.PostgresDeliveryActivationEffects, logger *slog.Logger) *deliverydecision.Worker {
	return &deliverydecision.Worker{
		Store: &store.PostgresDeliveryOutbox{DB: d.WorkerPool, Announcer: release.DeliveryActivation{
			EnvTargets: d.EnvTargetStore, Effects: effects,
			BaseDomain: cfg.BaseDomain, PublicDomain: cfg.PublicDomain,
		}},
		Renderer: NewDeliveryRenderer(cfg, d),
		Logger:   logger,
	}
}

// NewDeliveryRenderer is the render of the decision worker's starting operations, on the worker
// pool: the release's render input as a rollback renders it (the saved scaling, the active
// domains and the tenant's plan, with the platform's render settings), the environment's
// pause, and the changes the operation carries.
func NewDeliveryRenderer(cfg config.Config, d Deps) *release.OperatorRender {
	inputs := &scaling.ReleaseScaler{
		Releases: d.ReleaseStore,
		Builds:   d.BuildStore,
		Configs:  store.NewPostgresScalingStore(d.WorkerPool),
		Plans:    store.NewPlanLimitsStore(d.WorkerPool, cfg.BillingStanding),
		Render: scaling.RenderSettings{
			RegistryURL:           cfg.RegistryURL,
			BaseDomain:            cfg.BaseDomain,
			ClusterIssuer:         cfg.ClusterIssuer,
			CustomDomainTLSAtEdge: cfg.CustomDomainTLSAtEdge(),
			PrometheusAddress:     cfg.PrometheusAddress,
			ProgressiveDelivery:   cfg.ProgressiveDelivery,
			LeanResources:         cfg.LeanResources,
			CanaryPausePercent:    cfg.CanaryPausePercent,
		},
	}
	// A nil store in an interface field is not a nil field: leave it out.
	if d.DomainStore != nil {
		inputs.Domains = d.DomainStore
	}
	return &release.OperatorRender{
		Releases: d.ReleaseStore,
		Inputs:   inputs,
		Pause:    &store.PostgresDeliveryOutbox{DB: d.WorkerPool},
		Reader:   d.WorkerPool,
	}
}

// RequestOutbox is the delivery outbox a request role asks for operations on: it renders
// nothing itself and leaves every starting operation to the decision worker, which Build
// wires with its renderer wherever there is a worker pool.
func RequestOutbox(q db.DBTX) *store.PostgresDeliveryOutbox {
	return &store.PostgresDeliveryOutbox{DB: q, RendersStartingOperations: true}
}

func newDomainProvisioner(cfg config.Config, d Deps, logger *slog.Logger) *domains.DomainProvisioner {
	p := domains.NewDomainProvisioner(d.DomainStore, d.ReleaseStore, d.BuildStore, d.GitOps, d.Locker, logger,
		domains.DomainProvisionerConfig{
			Interval:              30 * time.Second,
			BaseDomain:            cfg.BaseDomain,
			RegistryURL:           cfg.RegistryURL,
			ClusterIssuer:         cfg.ClusterIssuer,
			CustomDomainTLSAtEdge: cfg.CustomDomainTLSAtEdge(),
			PrometheusAddress:     cfg.PrometheusAddress,
			ProgressiveDelivery:   cfg.ProgressiveDelivery,
			LeanResources:         cfg.LeanResources,
			CanaryPausePercent:    cfg.CanaryPausePercent,
			// The plan the deploy rendered with, from the same store (#682).
			Plans: store.NewPlanLimitsStore(d.WorkerPool, cfg.BillingStanding),
		})
	// The provisioner renders the running release again to add or remove a
	// host, and must write the saved scale, not the build's. On the background
	// pool: it renders for every tenant.
	p.WithSavedScaling(scaling.StoredScaling{Configs: store.NewPostgresScalingStore(d.WorkerPool)})
	// A deploy's manifest is in the GitOps repository before its release is the
	// active one; the provisioner must not render the previous one over it.
	p.WithLatestReleases(d.ReleaseStore)
	if d.Sync != nil {
		p.WithSync(d.Sync)
	}
	if cfg.CFZoneManagement && d.CFZone != nil {
		p.WithCFZone(&domainsadapter.CFZoneStatusAdapter{Client: d.CFZone})
	}
	return p
}

func newDomainHealthChecker(cfg config.Config, d Deps, logger *slog.Logger) *domains.DomainHealthChecker {
	checker := domains.NewDomainHealthChecker(d.DomainStore, logger, domains.DomainHealthCheckerConfig{
		CNAMETarget: CNAMETarget(cfg),
		GraceDays:   14,
		StaleDays:   7,
	})
	checker.WithDeployedApps(domains.ReleaseDeployedApps{Releases: d.ReleaseStore, Builds: d.BuildStore})
	checker.WithCertificates(domains.EdgeCertificateProber{})
	return checker
}

// NewReadinessSource builds the data-plane observation the readiness poller
// needs, or returns nil when LOOP_RUNTIME_DATA_PLANE_POLLER_ENABLED is off. Both
// binaries call it and refuse to start on its error, the same way they
// refuse an invalid configuration.
func NewReadinessSource(cfg config.Config) (environments.ReplicasReadySource, error) {
	if !cfg.DataPlanePollerEnabled {
		return nil, nil
	}
	source, err := environmentsadapter.NewPrometheusReplicasReadySource(cfg.DataPlanePollerPrometheusURL)
	if err != nil {
		return nil, fmt.Errorf("data-plane readiness poller: %w", err)
	}
	return source, nil
}

// NewTenantRegistry opens the clients of the ECR tenant registry that a process shares, or
// returns nil, nil when the tenant registry is not ECR (LOOP_RUNTIME_TENANT_REGISTRY_ECR). It
// reads the process's AWS account once, and every consumer built on it shares one session
// cache per tenant. Each binary calls it once and passes the result to every consumer.
func NewTenantRegistry(ctx context.Context, cfg config.Config) (*tenantregistry.AWS, error) {
	if !cfg.TenantRegistryECR {
		return nil, nil
	}
	clients, err := tenantregistry.NewAWSFromEnvironment(ctx, cfg.TenantRegistryRoleARN, cfg.TenantRegistrySessionSeconds)
	if err != nil {
		return nil, fmt.Errorf("tenant registry: %w", err)
	}
	return clients, nil
}

// errNoTenantRegistry is returned by a consumer of the ECR tenant registry built without its
// clients: the process skipped NewTenantRegistry.
func errNoTenantRegistry(consumer string) error {
	return fmt.Errorf("%s: the tenant registry is ECR and its clients are nil: open them once with NewTenantRegistry", consumer)
}

// NewImageSizeCap builds the image size cap of the build loop (#681) on the
// tenant registry and the plan limits, or returns nil when the tenant registry
// is not ECR (LOOP_RUNTIME_TENANT_REGISTRY_ECR). It reads and deletes through a
// session of the tenant-registry role tagged with the image's tenant, from the
// process's shared clients. Both binaries call it and refuse to start on its error.
func NewImageSizeCap(cfg config.Config, clients *tenantregistry.AWS, workerPool *db.PgxAdapter, logger *slog.Logger) (builds.ImageSizeCap, error) {
	if !cfg.TenantRegistryECR {
		return nil, nil
	}
	if clients == nil {
		return nil, errNoTenantRegistry("image size cap")
	}
	return &imagecheck.SizeCap{
		RegistryFor: clients.ImageCheck,
		// On the background pool: plan lookups carry no tenant scope.
		Limits:      enforcement.NewPlanLimiter(store.NewPlanLimitsStore(workerPool, cfg.BillingStanding), logger),
		RegistryURL: cfg.RegistryURL,
		UpgradeURL:  cfg.BillingUpgradeURL,
	}, nil
}

// NewTenantRepositories builds the lister and deleter of tenant image repositories (#1018) from
// the process's shared clients; nil, nil when the tenant registry is not ECR.
func NewTenantRepositories(cfg config.Config, clients *tenantregistry.AWS) (registrycleanup.Repositories, error) {
	if !cfg.TenantRegistryECR {
		return nil, nil
	}
	if clients == nil {
		return nil, errNoTenantRegistry("tenant registry cleanup")
	}
	// The API's role lists the registry; only a tenant's session deletes its repositories.
	return registrycleanup.ECRRepositories{
		List:      clients.Own(),
		ClientFor: func(tenant string) registrycleanup.DeleteAPI { return clients.Tenant(tenant) },
		Prefix:    registrycleanup.PrefixOf(cfg.RegistryURL),
	}, nil
}

// CNAMETarget is the hostname custom domains must CNAME to.
func CNAMETarget(cfg config.Config) string {
	return "cname." + cfg.BaseDomain
}

// sbomReconcileInterval paces the SBOM reconciler. A scan took about a minute in the builds
// measured on staging, so a pass every 15 seconds adds little to an SBOM.
const sbomReconcileInterval = 15 * time.Second

func newSBOMReconciler(_ config.Config, d Deps, logger *slog.Logger) *sbom.Reconciler {
	return &sbom.Reconciler{
		Store:       store.NewSBOMImageStore(d.WorkerPool),
		Scans:       d.SBOMScans,
		Credentials: d.SBOMCredentials,
		Registry:    d.SBOMRegistry,
		Interval:    sbomReconcileInterval,
		Logger:      logger.With("loop", "sbom-reconciler"),
	}
}

// NewSBOMScans is the build cluster's client for SBOM scans.
func NewSBOMScans(cfg config.Config) (*argo.WorkflowSubmitter, error) {
	scans, err := argo.NewWorkflowSubmitter(workflowSubmitterConfig(cfg))
	if err != nil {
		return nil, fmt.Errorf("sbom scans: %w", err)
	}
	return scans, nil
}
