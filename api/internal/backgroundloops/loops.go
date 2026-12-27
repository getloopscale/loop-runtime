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
	"github.com/getloopscale/loop-runtime/api/internal/builds/imagecheck"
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
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/projects"
	"github.com/getloopscale/loop-runtime/api/internal/registrycleanup"
	"github.com/getloopscale/loop-runtime/api/internal/release"
	"github.com/getloopscale/loop-runtime/api/internal/scaling"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
	"github.com/getloopscale/loop-runtime/api/internal/sse"
	"github.com/getloopscale/loop-runtime/pkg/enforcement"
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
	// DeliveryHosts authorizes hosts in the Tenant CR entry of an environment registered for
	// delivery (tenancy.TenantCRManager). Nil leaves the domains of every environment on the
	// GitOps path, since a domain change is asked for only after its hosts are authorized.
	DeliveryHosts release.DomainHostAuthorizer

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

	// TenantRepositories deletes tenant image repositories (#1018); nil when the tenant
	// registry is not ECR, which runs no registry cleanup.
	TenantRepositories registrycleanup.Repositories

	// SourceObjects removes the source archives the collector deletes from
	// SourceBucket. Nil runs no collector, which is right only where no source
	// archive is ever stored.
	SourceObjects sourcearchive.ObjectLister
	SourceBucket  string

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
		{"idempotency-cleaner", policy.NewIdempotencyCleaner(&store.PostgresIdempotencyStore{DB: d.WorkerPool}, logger, time.Hour).Start},
		{"event-pruner", sse.NewEventPruner(d.EventStore, logger, 24*time.Hour, time.Hour).Start},
		{"cell-metrics", placement.NewCellMetricsCollector(d.CellStore, logger, 60*time.Second).Start},
		{"build-gc", builds.NewBuildGC(&store.PostgresBuildGCStore{DB: d.WorkerPool}, logger, time.Hour, 30*24*time.Hour, 10).Start},
		// ADR-0047 audit_log retention (1 year); prunes nightly at 02:00.
		{"audit-log-pruner", audit.NewAuditLogPruner(&store.PostgresAuditLogPruneStore{Pool: d.WorkerPool.Pool}, audit.AuditLogPrunerOpts{Logger: logger}).Start},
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
		// the worker pool itself, in transactions of its own. The renderer renders a starting
		// operation from its release, or from the release the environment serves for a domain
		// change, with the domain changes it carries. It renders no scale, pause or resume
		// change yet, so no outbox asks for one.
		loops = append(loops, Loop{"delivery-decision", (&deliverydecision.Worker{
			Store: &store.PostgresDeliveryOutbox{DB: d.WorkerPool}, Logger: logger,
			Renderer: newDeliveryRenderer(cfg, d),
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
	if d.TenantRepositories != nil {
		loops = append(loops, Loop{"registry-cleanup", (&registrycleanup.Loop{
			Queue:        &store.PostgresRegistryRepositoryQueue{DB: d.WorkerPool},
			Repositories: d.TenantRepositories, DryRun: cfg.RegistrySweepDryRun, Logger: logger,
		}).Start})
	}
	if d.ReadinessSource != nil {
		loops = append(loops, Loop{"data-plane-readiness-poller",
			environments.NewReadinessPoller(d.ReadinessSource, d.EnvTargetStore, cfg.DataPlanePollerInterval, logger).Start})
	}
	return loops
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
	// The domains of an environment registered for delivery go to its cell's operator as
	// domain changes, which the delivery-decision loop renders.
	if changes := deliveryDomainChanges(d); changes != nil {
		p.WithDeliveryDomainChanges(changes)
	}
	return p
}

// deliveryDomainChanges asks for the domain changes of the environments registered for
// delivery, on the background pool; nil when nothing is delivered by operator.
func deliveryDomainChanges(d Deps) ports.DeliveryDomainChanges {
	if d.DeliveryHosts == nil || d.WorkerPool == nil || d.WorkerPool.Pool == nil {
		return nil
	}
	outbox := &store.PostgresDeliveryOutbox{DB: d.WorkerPool, RendersStartingOperations: true,
		RenderedConfigurationKinds: scaling.RenderedConfigurationKinds}
	return release.NewOperatorDomainChange(release.DomainChangeDeps{
		Reader: d.WorkerPool, Outbox: outbox,
		Requests: &release.LockedRequests{Pool: d.WorkerPool.Pool, Outbox: outbox},
		Hosts:    d.DeliveryHosts, Releases: d.ReleaseStore, Builds: d.BuildStore, Domains: d.DomainStore,
	})
}

// newDeliveryRenderer renders the starting delivery operations as a scale renders a release
// in its environment, on the background pool: it renders for every tenant.
func newDeliveryRenderer(cfg config.Config, d Deps) *scaling.DeliveryRenderer {
	return &scaling.DeliveryRenderer{
		Releases: d.ReleaseStore,
		Scaler: &scaling.ReleaseScaler{
			Releases: d.ReleaseStore, Builds: d.BuildStore,
			Configs: store.NewPostgresScalingStore(d.WorkerPool), Domains: d.DomainStore,
			Plans: store.NewPlanLimitsStore(d.WorkerPool, cfg.BillingStanding),
			Render: scaling.RenderSettings{
				RegistryURL:           cfg.RegistryURL,
				BaseDomain:            cfg.BaseDomain,
				ClusterIssuer:         cfg.ClusterIssuer,
				CustomDomainTLSAtEdge: cfg.CustomDomainTLSAtEdge(),
				PrometheusAddress:     cfg.PrometheusAddress,
				ProgressiveDelivery:   cfg.ProgressiveDelivery,
				LeanResources:         cfg.LeanResources,
			},
		},
	}
}

func newDomainHealthChecker(cfg config.Config, d Deps, logger *slog.Logger) *domains.DomainHealthChecker {
	checker := domains.NewDomainHealthChecker(d.DomainStore, logger, domains.DomainHealthCheckerConfig{
		CNAMETarget: CNAMETarget(cfg),
		GraceDays:   14,
		StaleDays:   7,
	})
	checker.WithDeployedApps(domains.ReleaseDeployedApps{Releases: d.ReleaseStore, Builds: d.BuildStore})
	checker.WithCertificates(domains.EdgeCertificateProber{})
	// A domain the checker fails leaves the list of its environment's domain changes.
	if changes := deliveryDomainChanges(d); changes != nil {
		checker.WithDeliveryDomainChanges(changes)
	}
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

// NewImageSizeCap builds the image size cap of the build loop (#681) on the
// tenant registry and the plan limits, or returns nil when the tenant registry
// is not ECR (LOOP_RUNTIME_TENANT_REGISTRY_ECR). The API's role needs
// ecr:DescribeImages, ecr:BatchGetImage and ecr:BatchDeleteImage on the tenant
// repositories. Both binaries call it and refuse to start on its error.
func NewImageSizeCap(ctx context.Context, cfg config.Config, workerPool *db.PgxAdapter, logger *slog.Logger) (builds.ImageSizeCap, error) {
	if !cfg.TenantRegistryECR {
		return nil, nil
	}
	registry, err := imagecheck.NewECRFromEnvironment(ctx)
	if err != nil {
		return nil, fmt.Errorf("image size cap: %w", err)
	}
	return &imagecheck.SizeCap{
		Registry: registry,
		// On the background pool: plan lookups carry no tenant scope.
		Limits:      enforcement.NewPlanLimiter(store.NewPlanLimitsStore(workerPool, cfg.BillingStanding), logger),
		RegistryURL: cfg.RegistryURL,
		UpgradeURL:  cfg.BillingUpgradeURL,
	}, nil
}

// NewTenantRepositories builds the deleter of tenant image repositories (#1018); nil, nil
// when the tenant registry is not ECR.
func NewTenantRepositories(ctx context.Context, cfg config.Config) (registrycleanup.Repositories, error) {
	if !cfg.TenantRegistryECR {
		return nil, nil
	}
	repositories, err := registrycleanup.NewECRFromEnvironment(ctx, cfg.RegistryURL)
	if err != nil {
		return nil, fmt.Errorf("tenant registry cleanup: %w", err)
	}
	return repositories, nil
}

// CNAMETarget is the hostname custom domains must CNAME to.
func CNAMETarget(cfg config.Config) string {
	return "cname." + cfg.BaseDomain
}
