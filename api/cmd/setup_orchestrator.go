// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"errors"
	"github.com/getloopscale/loop-runtime/api/internal/backgroundloops"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/builds/buildsadapter"
	"github.com/getloopscale/loop-runtime/api/internal/builds/buildshttp"
	"github.com/getloopscale/loop-runtime/api/internal/builds/imagecheck"
	"github.com/getloopscale/loop-runtime/api/internal/environments"
	"github.com/getloopscale/loop-runtime/api/internal/environments/pausehttp"
	"github.com/getloopscale/loop-runtime/api/internal/logs/logsadapter"
	"github.com/getloopscale/loop-runtime/api/internal/logs/logshttp"
	"github.com/getloopscale/loop-runtime/api/internal/projectmetrics/projectmetricshttp"
	"github.com/getloopscale/loop-runtime/api/internal/projects"
	"github.com/getloopscale/loop-runtime/api/internal/registrycleanup"
	"github.com/getloopscale/loop-runtime/api/internal/release/argocdhttp"
	"github.com/getloopscale/loop-runtime/api/internal/release/promotehttp"
	"github.com/getloopscale/loop-runtime/api/internal/release/releaseadapter"
	"github.com/getloopscale/loop-runtime/api/internal/release/releasehttp"
	"github.com/getloopscale/loop-runtime/api/internal/release/rollbackhttp"
	"github.com/getloopscale/loop-runtime/api/internal/status/statusadapter"
	"github.com/getloopscale/loop-runtime/api/internal/status/statushttp"
	"github.com/getloopscale/loop-runtime/api/internal/tenantregistry"

	"github.com/getloopscale/loop-runtime/api/internal/builds"

	"github.com/getloopscale/loop-runtime/api/internal/release"

	"github.com/getloopscale/loop-runtime/api/internal/scaling"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/logs/loki"
	"github.com/getloopscale/loop-runtime/api/internal/scaling/scalinghttp"
	"github.com/getloopscale/loop-runtime/pkg/enforcement"

	"github.com/getloopscale/loop-runtime/api/internal/gitops"
)

// planLimiterCapAdapter bridges *enforcement.PlanLimiter to the
// build.PlanCapChecker interface required by BuildOrchestrator (B15).
// Keeps the orchestrator package free of pkg/enforcement imports (DIP).
type planLimiterCapAdapter struct {
	limiter *enforcement.PlanLimiter
}

func (a *planLimiterCapAdapter) CheckReplicasValue(ctx context.Context, tenantID string, requested int) (bool, string, int, error) {
	if a == nil || a.limiter == nil {
		return true, "dev", 0, nil
	}
	result, err := a.limiter.CheckValue(ctx, tenantID, "max_replicas_per_service", requested)
	if err != nil {
		return false, "", 0, err
	}
	return result.Allowed, result.Plan, result.Limit, nil
}

// CheckProjectsValue resolves the per-Account project cap (M4). Mirrors
// CheckReplicasValue; satisfies store.ProjectCapChecker so the project-creation
// store can enforce the cap atomically. Returns (allowed, plan, cap) where
// cap < 0 = unlimited.
func (a *planLimiterCapAdapter) CheckProjectsValue(ctx context.Context, tenantID string, current int) (bool, string, int, error) {
	if a == nil || a.limiter == nil {
		return true, "dev", -1, nil // dev/no-limiter → unlimited (no enforcement)
	}
	result, err := a.limiter.CheckProjectsValue(ctx, tenantID, current)
	if err != nil {
		return false, "", 0, err
	}
	return result.Allowed, result.Plan, result.Limit, nil
}

// projectCapEnforcement is everything a project store needs to enforce the
// per-Account project cap, carried as ONE value so no store can be wired with
// half of it. Both halves are load-bearing:
//
//   - checker resolves the plan's cap (nil = unenforced, dev without a pool);
//   - crossTenant counts the Account's projects across ITS tenants. The request
//     pool is RLS-scoped to one tenant since migration 000062, so a store
//     counting through it turns a per-Account cap into a per-tenant one.
//
// planCap is the same adapter seen through the scaling port, so the build
// orchestrator's replica cap and its project cap come from one limiter.
type projectCapEnforcement struct {
	checker     store.ProjectCapChecker
	crossTenant db.DBTX
	planCap     builds.PlanCapChecker
}

// newProjectCapEnforcement builds the enforcement from the plan limiter and the
// cross-tenant (loop_runtime_worker) connection. A nil limiter yields the zero value:
// no enforcement, which is the dev-without-pool path.
func newProjectCapEnforcement(limiter *enforcement.PlanLimiter, crossTenant db.DBTX) projectCapEnforcement {
	if limiter == nil {
		return projectCapEnforcement{}
	}
	adapter := &planLimiterCapAdapter{limiter: limiter}
	return projectCapEnforcement{checker: adapter, crossTenant: crossTenant, planCap: adapter}
}

// wireProjectCap is the SINGLE path that wires the per-Account project cap onto
// a project store. Both project-creating stores — the API store and the
// build-orchestrator store — MUST go through here with the same
// projectCapEnforcement, so they can never diverge again: the divergence (one
// store capped, one not — then one store counting across tenants, one not) was
// the root cause of #106. A nil checker leaves the store unenforced.
func wireProjectCap(s *store.PostgresProjectStore, e projectCapEnforcement) {
	if s == nil || e.checker == nil {
		return
	}
	s.SetProjectCapChecker(e.checker)
	if e.crossTenant != nil {
		s.SetCrossTenantCounter(e.crossTenant)
	}
}

// OrchestratorDeps holds the build orchestrator and related handlers.
type OrchestratorDeps struct {
	Orchestrator        *builds.BuildOrchestrator
	BuildOrchestrator   buildshttp.BuildOrchestratorService
	LogsHandler         *logshttp.LogsHandler
	LogStreamHandler    *logshttp.LogStreamHandler
	RollbackHandler     *rollbackhttp.RollbackHandler
	PromoteHandler      *promotehttp.PromoteHandler
	AppRemovalHandler   *releasehttp.AppRemovalHandler
	PauseHandler        *pausehttp.Handler
	StatusHandler       *statushttp.StatusHandler
	MetricsProxyHandler *projectmetricshttp.MetricsProxyHandler // T1.2 J-18 — Prometheus query_range proxy (nil = degraded 503)
	ScaleHandler        *scalinghttp.ScaleHandler
	BuildListHandler    *buildshttp.BuildListHandler
	BuildStatsHandler   *buildshttp.BuildStatsHandler // J-06 D2 — Overview deploys aggregate
	ProjectDeleter      projects.Deleter
	ProjectDeletions    projects.DeletionScheduler
	TenantRepositories  registrycleanup.Repositories
	// BuildRegistry gives the SBOM reconciler a pull credential of each tenant.
	BuildRegistry       builds.BuildRegistry
	ArgoCallbackHandler *argocdhttp.ArgoCallbackHandler
	// ReleaseStatuses reads the deploy outcome of builds; nil when the release
	// store cannot answer it.
	ReleaseStatuses buildshttp.ReleaseStatusLookup
	// DeployFailures reads why a build's deploy failed (#428).
	DeployFailures buildshttp.DeployFailureLookup
	// GitOpsPusher is nil in a boot that has no GitOps repository.
	GitOpsPusher *gitops.GiteaGitOpsPusher
	// ReleaseScaler delivers stored scaling configs; nil without GitOps.
	// main gives it the cell capacity admission (#1027).
	ReleaseScaler *scaling.ReleaseScaler
}

// setupOrchestrator creates the build orchestrator, logs, rollback, status,
// build list handlers, project deleter, and ArgoCD callback handler.
// deployEnvironmentSecrets gives the delivery the confirmation that an
// environment's secrets are in its cluster, from the syncer that writes them.
// It returns a nil interface when the syncer is not wired, and a deploy then
// does not wait: its pods may start before a changed secret arrives (#119).
func deployEnvironmentSecrets(k8sDeps *K8sDeps, logger *slog.Logger) deploycontracts.EnvironmentSecrets {
	if k8sDeps == nil || k8sDeps.SecretK8sSync == nil {
		logger.Warn("secret K8s sync is not wired: a deploy does not wait for its secrets to reach the cluster")
		return nil
	}
	confirmation, ok := k8sDeps.SecretK8sSync.(deploycontracts.EnvironmentSecrets)
	if !ok {
		logger.Warn("the secret K8s sync cannot confirm delivery: a deploy does not wait for its secrets to reach the cluster")
		return nil
	}
	return confirmation
}

// promotionSecretResyncer is how a promote writes the target environment's
// stored secrets to its cluster. It is nil under the same conditions as the
// resync of a deploy.
func promotionSecretResyncer(stores *StoreDeps, k8sDeps *K8sDeps, logger *slog.Logger) release.PromotionSecretResyncer {
	if resyncer := newSecretResyncer(stores, k8sDeps, logger); resyncer != nil {
		return resyncer
	}
	return nil
}

// promotionAppExposer is how a promote makes its apps reachable in the target
// environment. Without a management cluster client there is nothing to ensure,
// and the orchestrator takes nil.
func promotionAppExposer(k8sDeps *K8sDeps) release.PromotionAppExposer {
	if k8sDeps == nil || k8sDeps.AppCRMgr == nil {
		return nil
	}
	return &buildsadapter.PromotionAppExposer{Ensurer: k8sDeps.AppCRMgr}
}

// projectDeleteEnvironments is what project deletion uses to take a project's
// environments off the tenant. Nil when there is no Tenant CR manager, as in a
// dev run without a management cluster, where there is no Application to delete.
func projectDeleteEnvironments(k8sDeps *K8sDeps) projects.ProjectDeleteEnvironments {
	if k8sDeps == nil || k8sDeps.TenantCRMgr == nil {
		return nil
	}
	return k8sDeps.TenantCRMgr
}

func setupOrchestrator(
	dbAdapter *db.PgxAdapter,
	stores *StoreDeps,
	workflows *WorkflowDeps,
	cfg config.Config,
	httpTransport *http.Transport,
	logger *slog.Logger,
	projectCap projectCapEnforcement,
	envEnsurer *environments.EnvironmentEnsurer,
	deploySecrets deploycontracts.EnvironmentSecrets,
	promotedApps release.PromotionAppExposer,
	promotedSecrets release.PromotionSecretResyncer,
	projectEnvironments projects.ProjectDeleteEnvironments,
	projectRepositories projects.ProjectDeleteRepositories,
	tenantRepositories registrycleanup.Repositories,
	tenantRegistry *tenantregistry.AWS,
	retirement *projects.EnvironmentRetirement,
) *OrchestratorDeps {
	// The orchestrator builds its OWN project store for the deploy-time
	// EnsureProject path (`loopscale deploy <new-name>`). It is wired through the same
	// wireProjectCap and the same projectCapEnforcement as the API store, so the
	// deploy path enforces the identical per-Account cap, counted across the
	// Account's tenants. A zero projectCap (dev without a pool) leaves both the
	// store and the scaling PlanCap unenforced; the orchestrator accepts nil.
	buildProjectStore := &store.PostgresProjectStore{DB: dbAdapter}
	wireProjectCap(buildProjectStore, projectCap)
	planCap := projectCap.planCap

	// B40 (CHG-2026-05-05-DOGFOOD-B40): instantiated BEFORE BuildOrchestrator
	// because the orchestrator depends on it via Deps.ScalingResolver. The
	// `scaleApply` closure below reuses the same scalingStore (single source
	// of truth for app_scaling_config IO).
	scalingStore := store.NewPostgresScalingStore(dbAdapter)
	scalingResolver, err := scaling.NewDBScalingResolver(scalingStore)
	if err != nil {
		// Unreachable with the store built on the line above; a wiring change
		// that breaks it must stop the process rather than deploy the yaml's
		// scaling while ignoring every persisted config.
		logger.Error("setup orchestrator: scaling resolver", "error", err)
		os.Exit(1)
	}

	// One container delivery activator serves both build activation and
	// rollback, so the two write through the same outbox. It used to be built inside NewBuildOrchestrator
	// as a fallback, which hid a concrete sqlc store in the build package and
	// left rollback on a separate inline copy of the same delivery steps.
	gitOpsDelivery := release.NewContainerDeliveryActivator(release.ContainerDeliveryDeps{
		ReleaseStore:      stores.ReleaseStore,
		EnvTargetStore:    stores.EnvTargetStore,
		EventStore:        stores.PgEventStore,
		Sync:              workflows.SyncClient,
		Locker:            stores.Locker,
		GitOps:            workflows.GitOpsPusher,
		ArgocdSyncTimeout: cfg.ArgocdSyncTimeout,
		// Sprint 6 / T3.1: per-app attestation persistence (signature + SBOM).
		// T1.3b: the sqlc-backed wrapper preserves the ALL-signed atomicity
		// invariant + F-S2-01 FK race closure (SaveAppAttestationsTx requires a
		// non-nil tx for the atomic release+attestation commit).
		AppAttestationStore: store.NewAppAttestationStoreSqlc(dbAdapter),
		// J-16 slice 3: deploy.succeeded outbox.
		DeployEventStore: store.NewDeployEventStoreSqlc(),
		Secrets:          deploySecrets,
	})
	// An environment registered for delivery deploys through the outbox to its cell's
	// operator; any other keeps GitOps. The registration is the only thing that picks.
	delivery := &release.DeliveryRouter{
		Operator: release.NewOperatorDeploy(release.OperatorDeployDeps{
			Reader:       dbAdapter,
			Outbox:       backgroundloops.RequestOutbox(dbAdapter),
			Pool:         dbAdapter.Pool,
			Releases:     stores.ReleaseStore,
			Attestations: store.NewAppAttestationStoreSqlc(dbAdapter),
		}),
		GitOps: gitOpsDelivery,
	}

	imageRegistry, err := imageRegistryCheck(cfg, tenantRegistry)
	if err != nil {
		// Building without the check would reuse expired digests again: refuse to start.
		logger.Error("the tenant registry check cannot start", "error", err)
		os.Exit(1)
	}
	// Every build ensures its repositories and gets a push credential of its own tenant.
	buildRegistry, err := newBuildRegistry(cfg, tenantRegistry)
	if err != nil {
		logger.Error("the build registry cannot start", "error", err)
		os.Exit(1)
	}
	// Project deletions run in the deletion worker (#1011); the orchestrator refuses a deploy
	// to a project or environment being deleted.
	projectDeletionStore := &store.PostgresProjectDeletionStore{DB: dbAdapter}
	orch := builds.NewBuildOrchestrator(orchestratorDeps(cfg, builds.BuildOrchestratorDeps{
		// A build resolves its source reference to the archive it downloads.
		Sources:         stores.SourceArchives,
		BuildRegistry:   buildRegistry,
		Deletions:       projectDeletionStore,
		BuildStore:      stores.BuildStore,
		ReleaseStore:    stores.ReleaseStore,
		EnvTargetStore:  stores.EnvTargetStore,
		ProjectStore:    buildProjectStore, // M5: cap-checker-wired store (closes #106)
		EventStore:      stores.PgEventStore,
		Workflow:        workflows.WorkflowSubmitter,
		Sync:            workflows.SyncClient,
		Locker:          stores.Locker,
		GitOps:          workflows.GitOpsPusher,
		Delivery:        delivery,
		PlanCap:         planCap,
		ScalingResolver: scalingResolver, // B40
		// T1.2 mitigation #3 of MEET-2026-05-12: per-sign cosign audit
		// log. AuditLogger reuses WriteAuditLog as the canonical SQL.
		AuditLogger: &store.AuditLogger{DB: dbAdapter},
		// Plan deploy-timeline-canonical-5-phases T5.1 — per-deploy
		// 5-phase aggregator spawn hook. Wired to a release_db-only
		// minimal source set as the canonical v1 — the other 4 source
		// adapters (loki_markers + argocd_app + loopruntimeapp_informer +
		// status_url_probe) are documented as the v1.1 production
		// follow-up per the plan's Open Questions section. Nil-safe.
		DeployTimelineSpawn: makeDeployTimelineSpawn(stores.PgEventStore),
		// J-16 slice 3 (MEET-2026-07-04-001): deploy.failed outbox emit on the
		// build-completed FAILED path.
		DeployEventStore: store.NewDeployEventStoreSqlc(),
		// A second build of a commit and source archive reuses the images an
		// earlier build of them signed, by digest, instead of building them again.
		SignedImages:  store.NewAppAttestationStoreSqlc(dbAdapter),
		ImageRegistry: imageRegistry,
	}))

	buildOrchestrator := &buildsadapter.BuildOrchestratorAdapter{
		Orch:        orch,
		BuildStore:  stores.BuildStore,
		AppImages:   store.NewAppAttestationStoreSqlc(dbAdapter),
		RegistryURL: cfg.RegistryURL,
	}

	// Build logs via Loki — uses a dedicated HTTP client with longer timeout.
	// Loki queries cross-cluster (mgmt → build NodePort) can take 15-30s for
	// large builds. The default httpClient has 10s timeout which causes
	// "context deadline exceeded" on most queries.
	lokiHTTPClient := &http.Client{
		Timeout:   30 * time.Second,
		Transport: httpTransport,
	}
	lokiClient := loki.NewClient(cfg.LokiURL, lokiHTTPClient, logger)
	logBuildStore := &logsadapter.LogBuildStoreAdapter{Store: stores.BuildStore}
	logsHandler := logshttp.NewLogsHandler(logBuildStore, lokiClient)
	logStreamHandler := logshttp.NewLogStreamHandler(logBuildStore, lokiClient, logshttp.LogStreamHandlerOpts{
		Logger: logger,
	})

	// Rollback orchestrator — coordinates release rollback with lock + state machine.
	// Re-delivery goes through the shared container delivery activator, which
	// waits for sync confirmation (bounded by cfg.ArgocdSyncTimeout) before the
	// orchestrator flips release state — the LIVE sponsor mandate of 2026-06-18.
	rollbackLog := store.NewRollbackStoreSqlc(dbAdapter)
	rollbackDeps := release.RollbackOrchestratorDeps{
		Log:          rollbackLog,
		Releases:     stores.ReleaseStore,
		EnvTargets:   stores.EnvTargetStore,
		Locker:       stores.Locker,
		Delivery:     delivery,
		PublicDomain: cfg.PublicDomain,
		Logger:       logger,
	}
	// A stored scaling config reaches the running Rollout through the GitOps
	// repository and an ArgoCD sync, the path a deploy uses (#113). Nil when
	// this boot has no GitOps pusher or sync client.
	var releaseScaler *scaling.ReleaseScaler
	if workflows.GitOpsPusher != nil && workflows.SyncClient != nil {
		releaseScaler = &scaling.ReleaseScaler{
			Releases: stores.ReleaseStore,
			Builds:   stores.BuildStore,
			Configs:  scalingStore,
			Domains:  stores.DomainStore,
			Locker:   stores.Locker,
			GitOps:   workflows.GitOpsPusher,
			Sync:     workflows.SyncClient,
			// A sync another ArgoCD operation holds back waits here for the
			// scale-sync loop (#686). Inserted under the caller's tenant.
			Queue: &store.PostgresScaleSyncQueue{DB: dbAdapter},
			// The tenant's plan, read the way the deploy and the domain provisioner
			// read it, so a scale renders the deployed PriorityClass (#682). On the
			// cross-tenant pool: an Account's plan may sit on a sibling tenant.
			Plans: store.NewPlanLimitsStore(projectCap.crossTenant, cfg.BillingStanding),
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
		// A rollback renders the older release for the environment as it is
		// now (#625). The saved config is delivered once more at the end, for a
		// scale saved while the rollback ran (#116).
		rollbackDeps.Renderer = releaseScaler
		rollbackDeps.SavedScale = releaseScaler
	}
	// An environment registered for delivery rolls back through the outbox: a new revision
	// with the target's render for the environment as it is now, which needs the scaler's
	// render. Without one, such a rollback is refused as not wired.
	operatorRollback := release.OperatorRollbackDeps{
		Reader:   dbAdapter,
		Outbox:   backgroundloops.RequestOutbox(dbAdapter),
		Pool:     dbAdapter.Pool,
		Releases: stores.ReleaseStore,
		Log:      rollbackLog,
	}
	if releaseScaler != nil {
		operatorRollback.Render = releaseScaler
	}
	rollbackDeps.Operator = release.NewOperatorRollback(operatorRollback)
	rollbackOrch := release.NewRollbackOrchestrator(rollbackDeps)
	rollbackService := &releaseadapter.RollbackServiceAdapter{Orchestrator: rollbackOrch}
	projectStore := &store.PostgresProjectStore{DB: dbAdapter}
	// The removal of an environment's last app renders through the scaler too, to read the
	// apps of the ACTIVE release; without one it is refused as not wired (#1999).
	removeAppDeps := release.OperatorRemoveAppDeps{
		Outbox:   backgroundloops.RequestOutbox(dbAdapter),
		Pool:     dbAdapter.Pool,
		Releases: stores.ReleaseStore,
	}
	if releaseScaler != nil {
		removeAppDeps.Render = releaseScaler
	}
	appRemovalHandler := releasehttp.NewAppRemovalHandler(projectStore, release.NewOperatorRemoveApp(removeAppDeps))
	rollbackHandler := rollbackhttp.NewRollbackHandler(projectStore, rollbackService, cfg.BaseDomain).
		WithReleaseLookup(&releaseadapter.RollbackReleaseLookupAdapter{Store: stores.ReleaseStore}).
		WithHistory(&releaseadapter.RollbackHistoryAdapter{Store: rollbackLog})

	// Promotion orchestrator — coordinates release promotion across environments
	promotionOrch := release.NewPromotionOrchestrator(release.PromotionOrchestratorDeps{
		Releases:   stores.ReleaseStore,
		EnvTargets: stores.EnvTargetStore,
		Renderer:   releaseScaler,
		GitPusher:  workflows.GitOpsPusher,
		Sync:       workflows.SyncClient,
		Locker:     stores.Locker,
		BaseDomain: cfg.BaseDomain,
		// 2026-06-30 (closes Red Team loop-console#120 sub-finding 3 — #61
		// regression): wire cfg.PublicDomain so the promote response URL is
		// the canonical user-facing host (prod-dev.getloopscale.app) not the
		// internal placeholder (loop-runtime.local). Empty PublicDomain falls back
		// to BaseDomain inside the orchestrator (back-compat for local
		// Tilt dev where LOOP_RUNTIME_PUBLIC_DOMAIN is unset). Mirrors the canonical
		// pattern already applied to ReleaseConvergenceLoop + SyncCallbackActivator.
		Apps:         promotedApps,
		SecretResync: promotedSecrets,
		Secrets:      deploySecrets,
		PublicDomain: cfg.PublicDomain,
		Logger:       logger,
	})
	promoteService := &releaseadapter.PromoteServiceAdapter{Orchestrator: promotionOrch}
	promoteHandler := promotehttp.NewPromoteHandler(projectStore, promoteService, cfg.BaseDomain)
	if envEnsurer != nil {
		// promote --to <new env> creates the target env like deploy does (#158).
		promoteHandler = promoteHandler.WithEnvironmentEnsurer(envEnsurer)
	}

	// Status handler — wires project, build, and release stores (H6 status endpoint)
	statusBuildStore := &statusadapter.StatusBuildStoreAdapter{Store: stores.BuildStore}
	statusReleaseStore := &statusadapter.StatusReleaseStoreAdapter{Store: stores.ReleaseStore, Rollbacks: rollbackLog}
	statusHandler := statushttp.NewStatusHandler(projectStore, statusBuildStore, statusReleaseStore, cfg.BaseDomain, cfg.PublicDomain, cfg.GrafanaBaseURL)
	// Desired replicas and the scaling block follow the saved scale
	// configuration: a scale changes the running app without a build (#116).
	statusHandler.SetScaleReader(statusadapter.StatusScaleAdapter{
		Builds: stores.BuildStore,
		Stored: scaling.StoredScaling{Configs: scalingStore},
	})
	// Ready replicas and the 5xx share come from the series the cells record
	// per tenant app. Without a Prometheus the fields are omitted.
	if url := metricsPrometheusURL(cfg); url != "" {
		statusMetrics, metricsErr := statusadapter.NewPrometheusStatusMetrics(url)
		if metricsErr != nil {
			logger.Warn("status: Prometheus client not built; replicas_ready and traffic_5xx_pct_1h are omitted", "error", metricsErr)
		} else {
			statusHandler.SetMetricsSource(statusMetrics)
		}
	}

	// Prometheus query_range proxy for the Status page KPI strip and the
	// SignalDetailSheet histograms, on the Prometheus the API pod reaches
	// (metricsPrometheusURL). With none, the handler gets nil and answers 503
	// prometheus_not_configured: the degraded UI is the disabled state. Hermetic
	// Go tests inject httptest-backed fakes.
	var promClient projectmetricshttp.PrometheusQueryClient
	if url := metricsPrometheusURL(cfg); url != "" {
		promClient = projectmetricshttp.NewPrometheusClient(url, nil)
	}
	metricsProxyHandler := projectmetricshttp.NewMetricsProxyHandler(projectStore, promClient)

	// Scale handler — scaling configuration for apps (KEDA scale-to-zero gate).
	// Plan T2.2: real persistence via PostgresScalingStore (was: stub-202 returning acknowledged).
	// The closure adapts scale.ScaleConfigInput ↔ store.ScalingConfig (avoids circular import).
	// scalingStore declared above (before BuildOrchestrator) — single instance
	// shared by scaleApply (write path) and ScalingResolver (read path).
	// T7.1 of deep-review-remediation-plan (closes find_data_003 HIGH).
	// CLAUDE.md Rule 6 requires every (tenant, project, environment) mutation
	// to acquire withEnvironmentLock. Previously, scaleApply called
	// scalingStore.Upsert(dbAdapter, ...) directly, bypassing the lock.
	// Two concurrent `loopscale scale` calls on the same env could TOCTOU-race the
	// read-current/write-new sequence inside Upsert. Now wrapped in WithLock
	// so concurrent attempts serialize via pg_advisory_xact_lock.
	scaleApply := func(ctx context.Context, in scalinghttp.ScaleConfigInput) (bool, error) {
		var changed bool
		err := stores.Locker.WithLock(ctx, in.TenantID, in.ProjectID, in.Environment, func(tx db.DBTX) error {
			c := &store.ScalingConfig{
				TenantID:        in.TenantID,
				ProjectID:       in.ProjectID,
				Environment:     in.Environment,
				AppName:         in.AppName,
				MinReplicas:     in.MinReplicas,
				MaxReplicas:     in.MaxReplicas,
				TargetCPUPct:    in.TargetCPUPct,
				TargetMemoryPct: in.TargetMemoryPct,
				ScaleToZero:     in.ScaleToZero,
				UpdatedBy:       in.UpdatedBy,
			}
			_, ch, upErr := scalingStore.Upsert(ctx, tx, c)
			if upErr != nil {
				return upErr
			}
			changed = ch
			return nil
		})
		return changed, err
	}
	scaleHandler := scalinghttp.NewScaleHandler(projectStore, scaleApply, cfg.KEDAEnabled)
	scaleHandler.SetProgressiveDelivery(cfg.ProgressiveDelivery)
	// Refuse a scale of an app the environment's active release does not declare:
	// such a config scales nothing, yet the request answered 200.
	scaleHandler.SetAppLookup(scaling.ReleaseAppLookup{Releases: stores.ReleaseStore})
	// Without a deliverer only the next deploy reads a stored config, and the
	// endpoint answers "saved" (#113).
	// The changes of configuration of an environment registered for delivery (scale, pause,
	// resume) go through the outbox: the decision worker renders the revision and the cell's
	// operator applies it. One instance serves every handler that asks for one.
	operatorConfiguration := release.NewOperatorConfiguration(release.OperatorConfigurationDeps{
		Outbox: backgroundloops.RequestOutbox(dbAdapter), Pool: dbAdapter.Pool,
	})
	// A scale of any other environment keeps GitOps.
	scaleHandler.SetOperator(&release.OperatorScale{Configuration: operatorConfiguration, Configs: scalingStore})
	// The pause and the resume of an environment registered for delivery.
	pauseHandler := pausehttp.NewHandler(projectStore, operatorConfiguration)
	if releaseScaler != nil {
		scaleHandler.SetDeliverer(releaseScaler)
	} else {
		logger.Warn("scale: no GitOps pusher or sync client in this boot; a scale is stored and applied by the next deploy")
	}
	// Red Team loop-console#101 absorption (2026-06-27): wire the same
	// plan-cap checker the build path uses so the scale endpoint can
	// reject Starter:replicas:999 (and equivalent per-tier overshoots).
	// Without this, the scale path silently bypassed the cap.
	if planCap != nil {
		scaleHandler.SetReplicasChecker(planCap)
	} else {
		// Issue #137 — planCap is nil only when there is no database, hence no
		// PlanLimiter and no plan to enforce. Say so explicitly: the guard below
		// must be able to tell this from a dropped SetReplicasChecker call.
		scaleHandler.WaiveReplicaCapEnforcement("no database in this boot — no PlanLimiter, so no plan to enforce")
		logger.Warn("scale: per-plan replica cap DISABLED — no PlanLimiter in this boot (no database); tenants may request any replica count")
	}
	// audit M02 #14 + issue #137: panic-on-regression guard. MUST run AFTER the
	// wiring above — it asserts both the apply closure and a decision about cap
	// enforcement, and neither exists before this point.
	scaleHandler.EnsureProductionWired()

	// Build list handler — lists builds for a project with optional env
	// filter PLUS exposes GET /api/v1/projects/{name}/build-envs (T2.2).
	// Plan 2026-06-08-dashboard-screens-review-fixes T2.2 + EC-2
	// SEPA-CRITICAL: NewBuildListHandlerWithGate wires the ProjectStore
	// so the /build-envs endpoint can reject cross-tenant probes with
	// 404 PROJECT_NOT_FOUND (existence-leak prevention) BEFORE the
	// underlying ListEnvsForProject query runs.
	buildListHandler := buildshttp.NewBuildListHandlerWithGate(
		&buildsadapter.BuildListStoreAdapter{Store: stores.BuildStore},
		projectStore,
	)
	releaseStatuses, _ := stores.ReleaseStore.(buildshttp.ReleaseStatusLookup)
	if releaseStatuses != nil {
		buildListHandler = buildListHandler.WithReleaseStatuses(releaseStatuses)
	} else {
		logger.Warn("the release store cannot report deploy outcomes: builds are served without deploy_status")
	}

	// J-06 D2: the Overview deploys-aggregate needs the concrete sqlc store
	// (BuildStatsByDay is not on the db.BuildStore interface — ISP). A fresh
	// BuildStoreSqlc off the same dbAdapter mirrors main.go's admission-querier.
	buildStatsHandler := buildshttp.NewBuildStatsHandler(
		&buildsadapter.BuildStatsStoreAdapter{Store: store.NewBuildStoreSqlc(dbAdapter)},
	)

	// Project deleter: the deletion worker on the leader runs it for each recorded deletion,
	// under the deletion's tenant (#1011). WorkflowCanceller stops running Argo Workflows
	// during deletion (DF-2.1).
	var projectRegistry projects.ProjectDeleteRegistry
	if tenantRepositories != nil {
		projectRegistry = registrycleanup.ProjectRegistry{Repositories: tenantRepositories}
	}
	projectDeleter := projects.NewProjectDeleter(projects.ProjectDeleterDeps{
		BuildStore:        stores.BuildStore,
		EnvTargetStore:    stores.EnvTargetStore,
		ReleaseStore:      stores.ReleaseStore,
		ProjectStore:      &store.PostgresProjectStore{DB: dbAdapter},
		ScalingStore:      scalingStore,
		Locker:            stores.Locker,
		GitOps:            workflows.GitOpsPusher,
		WorkflowCanceller: workflows.WorkflowSubmitter,
		Environments:      projectEnvironments,
		Repositories:      projectRepositories,
		Registry:          projectRegistry,
		Demands:           &store.PostgresEnvironmentDemandCleaner{DB: dbAdapter},
		Domains:           stores.DomainStore,
		Retirement:        retirement,
	})

	// ArgoCD sync callback activator — processes webhook from ArgoCD Notifications.
	// Push-based activation: ArgoCD notifies when sync completes instead of API polling.
	// release-blockers-2026-06-25-set v1.1 #61: cfg.PublicDomain is the
	// canonical public wildcard (LOOP_RUNTIME_PUBLIC_DOMAIN) — same source
	// status.go uses — so deploy.completed SSE URL matches `loopscale status`.
	// Empty PublicDomain → fall back to BaseDomain (preserves pre-#61
	// behavior for envs without a public override).
	syncCallbackActivator := release.NewSyncCallbackActivator(
		stores.ReleaseStore, stores.EnvTargetStore, stores.Locker, stores.EventStore, cfg.BaseDomain, cfg.PublicDomain, logger,
	).WithDeployEventStore(store.NewDeployEventStoreSqlc()) // J-16 slice 3 — deploy.succeeded outbox
	// The activator identifies the Application's tenant and environment from its
	// runtime.getloopscale.com/{tenant,environment} labels — the only decoder, since the
	// "{tenant}-{project}-{env}" name cannot be split positionally. Without the
	// mgmt dynamic client the callback cannot identify releases and activation
	// falls to the convergence loop.
	if mgmtDynamic := buildMgmtDynamicClient(cfg, logger); mgmtDynamic != nil {
		syncCallbackActivator = syncCallbackActivator.WithAppLabelReader(
			releaseadapter.NewDynamicArgoAppLabelReader(mgmtDynamic, "argocd"),
		)
		logger.Info("sync callback activator: label-based lookup wired")
	} else {
		logger.Warn("sync callback activator: dynamic client unavailable; callback activation disabled, the convergence loop activates releases")
	}
	argoCallbackHandler := argocdhttp.NewArgoCallbackHandler(syncCallbackActivator, logger, cfg.ArgoCallbackSecret)

	return &OrchestratorDeps{
		ReleaseScaler:       releaseScaler,
		GitOpsPusher:        workflows.GitOpsPusher,
		ReleaseStatuses:     releaseStatuses,
		DeployFailures:      stores.PgEventStore,
		Orchestrator:        orch,
		BuildOrchestrator:   buildOrchestrator,
		LogsHandler:         logsHandler,
		LogStreamHandler:    logStreamHandler,
		RollbackHandler:     rollbackHandler,
		PromoteHandler:      promoteHandler,
		AppRemovalHandler:   appRemovalHandler,
		PauseHandler:        pauseHandler,
		StatusHandler:       statusHandler,
		MetricsProxyHandler: metricsProxyHandler,
		ScaleHandler:        scaleHandler,
		BuildListHandler:    buildListHandler,
		BuildStatsHandler:   buildStatsHandler,
		ProjectDeleter:      projectDeleter,
		ProjectDeletions:    projects.DeletionScheduler{Store: projectDeletionStore, Targets: stores.EnvTargetStore},
		TenantRepositories:  tenantRepositories,
		BuildRegistry:       buildRegistry,
		ArgoCallbackHandler: argoCallbackHandler,
	}
}

// metricsPrometheusURL is the Prometheus the Status page's metrics are queried on. The
// API sends those queries itself, so it prefers the Prometheus the API pod reaches
// (LOOP_RUNTIME_DATA_PLANE_POLLER_PROMETHEUS_URL) over LOOP_RUNTIME_PROMETHEUS_ADDRESS, which is
// written into canary analyses that run on the cells and may name a host only they
// resolve.
func metricsPrometheusURL(cfg config.Config) string {
	if cfg.DataPlanePollerPrometheusURL != "" {
		return cfg.DataPlanePollerPrometheusURL
	}
	return cfg.PrometheusAddress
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

// imageRegistryCheck is the check of reusable signed images. With an ECR tenant registry the
// lifecycle policy of the tenant repositories expires old images, so a reused digest is
// checked against the registry, through the tenant's session, and built again when the
// registry no longer holds it (#73).
func imageRegistryCheck(cfg config.Config, tenantRegistry *tenantregistry.AWS) (builds.ImageRegistry, error) {
	if !cfg.TenantRegistryECR {
		return nil, nil
	}
	if tenantRegistry == nil {
		return nil, errors.New("signed image check: the tenant registry is ECR and its clients are nil")
	}
	return &imagecheck.PresentImages{RegistryFor: tenantRegistry.ImageCheck, RegistryURL: cfg.RegistryURL}, nil
}
