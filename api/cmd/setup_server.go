// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"github.com/getloopscale/loop-runtime/api/internal/projects/projectshttp"
	"log/slog"

	"github.com/getloopscale/loop-runtime/api/internal/builds/admission"
	"github.com/getloopscale/loop-runtime/api/internal/builds/argo"
	"github.com/getloopscale/loop-runtime/api/internal/builds/buildsadapter"
	"github.com/getloopscale/loop-runtime/api/internal/builds/buildshttp"
	"github.com/getloopscale/loop-runtime/api/internal/environments"
	"github.com/getloopscale/loop-runtime/api/internal/environments/environmentsadapter"
	"github.com/getloopscale/loop-runtime/api/internal/environments/environmentshttp"
	"github.com/getloopscale/loop-runtime/api/internal/placement/placementadapter"
	"github.com/getloopscale/loop-runtime/api/internal/source"
	"github.com/getloopscale/loop-runtime/api/internal/teams"
	"github.com/getloopscale/loop-runtime/api/internal/teams/teamshttp"

	"github.com/getloopscale/loop-runtime/api/internal/release"

	previewsvc "github.com/getloopscale/loop-runtime/api/internal/preview"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"

	"github.com/getloopscale/loop-runtime/api/internal/audit/audithttp"
	"github.com/getloopscale/loop-runtime/api/internal/billing/billinghttp"
	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/domains/domainshttp"
	"github.com/getloopscale/loop-runtime/api/internal/health/healthhttp"
	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/middleware/observability"
	policy "github.com/getloopscale/loop-runtime/api/internal/middleware/policy"
	ratelimit "github.com/getloopscale/loop-runtime/api/internal/middleware/ratelimit"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	"github.com/getloopscale/loop-runtime/api/internal/preview/previewadapter"
	previewroutes "github.com/getloopscale/loop-runtime/api/internal/preview/previewhttp"
	"github.com/getloopscale/loop-runtime/api/internal/projects"
	"github.com/getloopscale/loop-runtime/api/internal/server"
	"github.com/getloopscale/loop-runtime/api/internal/timeline/aggregator"
	"github.com/getloopscale/loop-runtime/api/internal/timeline/timelineadapter"
	"github.com/getloopscale/loop-runtime/pkg/enforcement"
	pkglogging "github.com/getloopscale/loop-runtime/pkg/logging"
)

// argoCDScope says whether a connected cell has spec.scope.argocd (placement.DynamicRouter).
type argoCDScope interface{ AnyCellUsesArgoCD() bool }

// setupHealthServices creates deep health checkers for critical dependencies. With a token
// provider in workflows, its own check comes first: a provider that holds no token yet, on
// the empty Secret pre-core wrote before the argocd-token seed, refuses deploys and degrades
// the deep health, and the readiness probe stays out of it (#1016, #1402).
//
// Argo CD, its token and Gitea count only while argo says a connected cell has
// spec.scope.argocd: an install whose cells all deliver without Argo CD does not read
// degraded or refuse deploys for them (#1921). argo is asked on every check, so a cell that
// changes scope counts from the router's next refresh, without a restart. A nil argo keeps
// them counting.
func setupHealthServices(cfg config.Config, workflows *WorkflowDeps, argo argoCDScope) []healthhttp.ServiceHealthChecker {
	var healthServices []healthhttp.ServiceHealthChecker
	if !cfg.HasDeliveryPlane() {
		// No Argo CD and no Gitea run where there is no delivery plane (#1912).
		return nil
	}
	if workflows != nil {
		if token, ok := workflows.ArgoCDToken.(healthhttp.ServiceHealthChecker); ok {
			healthServices = append(healthServices, token)
		}
	}
	if cfg.ArgocdURL != "" {
		healthServices = append(healthServices, healthhttp.NewHTTPServiceChecker(
			"argocd", cfg.ArgocdURL+"/api/v1/applications", cfg.ArgocdToken, nil))
	}
	if cfg.GiteaURL != "" {
		healthServices = append(healthServices, healthhttp.NewHTTPServiceChecker(
			"gitea", cfg.GiteaURL+"/api/v1/repos/search?limit=1", cfg.GiteaToken, nil))
	}
	if argo == nil {
		return healthServices
	}
	for i, svc := range healthServices {
		healthServices[i] = healthhttp.RequiredWhile(argo.AnyCellUsesArgoCD, svc)
	}
	return healthServices
}

// serverWiring is everything buildServerConfig composes. main.go passes nil
// for the database-backed groups (dbAdapter, dbDeps, stores) on the
// no-database boot, and for orchDeps, ghDeps, cellRouter and cellStore when
// their setup was skipped; k8sDeps is never nil (setupK8s failing exits).
type serverWiring struct {
	cfg       config.Config
	dbAdapter *db.PgxAdapter
	// crossTenant is the background pool (loop_runtime_worker), asserted able to
	// cross tenants at boot. Tenant provisioning runs on it; nil without a
	// database.
	crossTenant *db.PgxAdapter
	dbDeps      *DatabaseDeps
	stores      *StoreDeps
	orchDeps    *OrchestratorDeps
	ghDeps      *GitHubDeps
	k8sDeps     *K8sDeps
	// envCreator creates environments on the path their cell delivers by
	// (newEnvironmentCreator).
	envCreator *environments.DeliveryRegistration
	cellRouter placement.Router
	cellStore  *store.PostgresCellStore
	// capacity measures the cells for placement and for the admission of
	// deploys and scales (newCellCapacity). Nil builds one from crossTenant.
	capacity       *placement.RoundRobinEngine
	domainHandler  *domainshttp.DomainHandler
	buildHandler   *buildshttp.BuildHandler
	healthServices []healthhttp.ServiceHealthChecker
	// deployDependencies is the check of healthServices the deploy routes read (#1016).
	deployDependencies *healthhttp.DependencyMonitor
	tokenValidator     auth.TokenValidator
	rateLimiter        *ratelimit.RateLimiter
	shutdownCtx        context.Context
	shutdownCancel     context.CancelFunc
	logger             *slog.Logger
}

// buildServerConfig assembles the server.Config from the dependency groups.
// Each wire* step reads only the group it is named after and returns early
// when that group is nil, so no field is read above its own guard — the
// B-104 no-database boot panic was exactly that.
func buildServerConfig(w serverWiring) server.Config {
	sc := baseServerConfig(w)
	wireDatabaseDeps(&sc, w)
	wireCostEnforcement(&sc, w)
	wireStores(&sc, w)
	wireOrchestrator(&sc, w)
	wireGitHub(&sc, w)
	wireDatabaseHandlers(&sc, w)
	wireAdmin(&sc, w)
	wirePGPoolGate(&sc, w)
	wirePreviews(&sc, w)
	wirePlacement(&sc, w)
	return sc
}

func baseServerConfig(w serverWiring) server.Config {
	cfg := w.cfg
	return server.Config{
		Port:        cfg.Port,
		MetricsPort: cfg.MetricsPort,
		Logger:      w.logger,
		// ContextLogger enriches every handler's request-scoped logger with
		// correlation_id and, from the span OtelHTTP opened, trace_id.
		ContextLogger:      pkglogging.NewContextLogger(w.logger, observability.TraceIDs),
		HealthServices:     w.healthServices,
		DeployDependencies: w.deployDependencies,
		TokenValidator:     w.tokenValidator,
		TenantCRMgr:        w.k8sDeps.TenantCRMgr,
		TenantCellResolver: tenantCellResolver(w.cellStore),
		DomainHandler:      w.domainHandler,
		BuildHandler:       w.buildHandler,
		BuildAttestationHandler: buildshttp.NewBuildAttestationHandler(
			store.NewPostgresAttestationStore(w.dbAdapter), w.logger,
		),
		// Per-app SBOM endpoint over the release_app_attestations sidecar. With
		// no object uploader (no S3 in dev) it serves metadata without a
		// download.
		BuildSBOMHandler: buildshttp.NewBuildSBOMHandler(
			&buildsadapter.AppSBOMStore{Inner: store.NewAppAttestationStoreSqlc(w.dbAdapter)},
			toSBOMObjectReader(w.stores),
			sbomBucket(cfg),
			w.logger,
		),
		EnvironmentHandler: newEnvironmentHandler(w),
		ShutdownCtx:        w.shutdownCtx,
		ShutdownCancel:     w.shutdownCancel,
		IsProduction:       cfg.IsProduction(),
		DeliveryPlane:      cfg.DeliveryPlane,
		CORSAllowedOrigin:  cfg.CORSAllowedOrigin,
		Secrets:            server.SecretsConfig{K8sSync: w.k8sDeps.SecretK8sSync},
		Guards: server.RouteGuards{
			RateLimiter: w.rateLimiter,
			UpgradeURL:  cfg.BillingUpgradeURL,
		},
		Timeouts: server.HTTPTimeouts{
			ReadHeader: cfg.ReadHeaderTimeout,
			Read:       cfg.ReadTimeout,
			Idle:       cfg.IdleTimeout,
			Shutdown:   cfg.GracefulShutdownTime,
		},
		SSE: server.SSEConfig{
			HeartbeatInterval:    cfg.SSEHeartbeatInterval,
			PollInterval:         cfg.SSEPollInterval,
			SafetyTimeout:        cfg.SSESafetyTimeout,
			MaxConcurrentStreams: int64(cfg.SSEMaxConcurrentStreams),
		},
	}
}

// newEnvironmentHandler applies each collaborator only when the group that
// provides it exists. The project lookup is the cross-tenant gate (EC-1): the
// handler falls open without it, and it is absent only when there is no
// database — the same condition that makes the routes it guards unreachable.
func newEnvironmentHandler(w serverWiring) *environmentshttp.EnvironmentHandler {
	h := environmentshttp.NewEnvironmentHandler(deliveryAwareEnvironments{TenantCRManager: w.k8sDeps.TenantCRMgr, creator: w.envCreator})
	if w.envCreator != nil {
		h = h.WithEnvironmentCreator(w.envCreator)
	}
	if w.dbAdapter != nil {
		h = h.WithKPILookup(&environmentsadapter.EnvKPILookup{DB: w.dbAdapter})
		h = h.WithReadiness(&environmentsadapter.EnvReadinessLookup{DB: w.dbAdapter})
		// An environment whose last app was removed answers status "empty" (#1999).
		h = h.WithEmptiness(&store.PostgresDeliveryOutbox{DB: w.dbAdapter})
		// The pause and the components of each environment registered for delivery.
		h = h.WithDeliveryHealth(&store.PostgresDeliveryOutbox{DB: w.dbAdapter})
	}
	if w.stores != nil {
		h = h.WithPreviewSlotLookup(&environmentsadapter.PreviewSlotLookup{Store: w.stores.PreviewSlotStore})
	}
	if w.dbDeps != nil {
		h = h.WithProjectLookup(&environmentsadapter.EnvProjectLookupAdapter{Store: w.dbDeps.ProjectStore})
	}
	// DELETE records the same deletion as the project routes (#1031).
	if w.orchDeps != nil && w.dbDeps != nil {
		h = h.WithDeletions(projects.EnvironmentDeletions{Scheduler: w.orchDeps.ProjectDeletions, Projects: w.dbDeps.ProjectStore})
	}
	if w.orchDeps != nil && w.orchDeps.GitOpsPusher != nil {
		h = h.WithGitOpsPathPreparer(w.orchDeps.GitOpsPusher)
	}
	return h
}

func wireDatabaseDeps(sc *server.Config, w serverWiring) {
	if w.dbDeps == nil {
		return
	}
	sc.MemberStore = w.dbDeps.MemberStore
	sc.ProjectStore = w.dbDeps.ProjectStore
	sc.DB = w.dbDeps.DBHealth
	sc.Guards.PlanLimiter = w.dbDeps.PlanLimiter
	// The routes that build, deploy or change what runs refuse a suspended Account (#1388),
	// reading the standing through the store the plan gates read the plan through.
	if w.dbDeps.PlanLimits != nil {
		sc.Guards.Standing = w.dbDeps.PlanLimits
	}
	if w.dbDeps.PlanLimiter != nil {
		sc.Guards.PlanUsage = planUsage{
			PostgresPlanUsageStore: store.NewPostgresPlanUsageStore(w.dbDeps.DBAdapter.Pool),
			environments:           environments.PlanUsageFromEnvironments(w.k8sDeps.TenantCRMgr),
		}
	}
	// The project store doubles as the secrets cross-tenant binding checker:
	// a cross-tenant attempt and a nonexistent project answer the same 404
	// (CWE-204).
	sc.Secrets.ProjectChecker = w.dbDeps.ProjectStore
}

// wireCostEnforcement installs the HTTP 402 cost-cap enforcer and hands the
// canonical plan-tier store to the handlers that resolve a tier. Without a
// working PlanLimiter the enforcer stays nil and the middleware passes
// through; before migration 000017 the cost store has no rows and the cap
// checker fails open (no usage counted).
func wireCostEnforcement(sc *server.Config, w serverWiring) {
	if w.dbDeps == nil || w.dbDeps.PlanLimits == nil || w.dbDeps.PlanLimiter == nil {
		return
	}
	// The same store PlanLimiter reads the plan through, so every tier gate
	// and the limiter agree on a tenant's plan.
	limitsStore := w.dbDeps.PlanLimits
	sc.Guards.CostEnforcer = policy.NewCostEnforcer(
		enforcement.NewCapChecker(store.NewSQLCostStore(w.dbAdapter)),
		store.NewPlanReader(limitsStore), w.logger)
	// Without the tier store the scale and status handlers fall back to
	// starter even for a team subscription (#123); the router wires the
	// project handler from sc.PlanTierStore.
	if w.orchDeps != nil && w.orchDeps.ScaleHandler != nil {
		w.orchDeps.ScaleHandler.SetPlanTierStore(limitsStore)
	}
	if w.orchDeps != nil && w.orchDeps.StatusHandler != nil {
		w.orchDeps.StatusHandler.SetPlanTierStore(limitsStore)
	}
	sc.PlanTierStore = limitsStore
}

func wireStores(sc *server.Config, w serverWiring) {
	stores := w.stores
	if stores == nil {
		return
	}
	sc.SourceArchives = stores.SourceArchives
	sc.ObjectUploader = stores.ObjUploader
	sc.SourceBucket = w.cfg.SourceBucket
	sc.EnvBlocklistMode = source.EnvBlocklistMode(w.cfg.EnvBlocklistMode)
	sc.EventStore = stores.EventStore
	// Secret writes take the same environment lock as deploys, so they
	// serialize on the same (tenant, project, env) key.
	sc.Secrets.EnvLocker = stores.Locker
	sc.BuildStoreReader = stores.BuildStoreReader
	// Deploy Timeline read store: omitted (route not registered) when either
	// the build lookup or the event store is missing.
	if blu, ok := stores.BuildStoreReader.(aggregator.BuildLookup); ok && stores.EventStore != nil {
		sc.DeployTimelineStore = aggregator.NewPostgresDeployTimelineStore(
			blu, timelineadapter.NewDeployTimelineSSEReader(stores.EventStore))
	}
	sc.Secrets.Store = stores.SecretStore
	sc.BootstrapSecret = w.cfg.BootstrapSecret
}

func wireOrchestrator(sc *server.Config, w serverWiring) {
	o := w.orchDeps
	if o == nil {
		return
	}
	sc.ArgoCallbackHandler = o.ArgoCallbackHandler
	sc.LogsHandler = o.LogsHandler
	sc.LogStreamHandler = o.LogStreamHandler
	sc.RollbackHandler = o.RollbackHandler
	sc.PromoteHandler = o.PromoteHandler
	sc.AppRemovalHandler = o.AppRemovalHandler
	sc.PauseHandler = o.PauseHandler
	sc.StatusHandler = o.StatusHandler
	sc.MetricsProxyHandler = o.MetricsProxyHandler
	sc.ScaleHandler = o.ScaleHandler
	sc.BuildListHandler = o.BuildListHandler
	sc.BuildStatsHandler = o.BuildStatsHandler
	sc.ProjectDeletions = o.ProjectDeletions
}

func wireGitHub(sc *server.Config, w serverWiring) {
	if w.ghDeps == nil {
		return
	}
	sc.GitHubWebhookHandler = w.ghDeps.WebhookHandler
	sc.RepositoryHandler = w.ghDeps.RepoHandler
	sc.IntegrationsGitHubHandler = w.ghDeps.IntegrationsHandler
}

// wireDatabaseHandlers wires the handlers that only need the request pool.
func wireDatabaseHandlers(sc *server.Config, w serverWiring) {
	d := w.dbAdapter
	if d == nil {
		return
	}
	sc.Guards.IdempotencyStore = &store.PostgresIdempotencyStore{DB: d}
	sc.Secrets.AuditLogger = &store.AuditLogger{DB: d}
	// GET /api/v1/billing: plan + usage, and the three cost metrics once the
	// cost store is reachable. The engine does NOT issue billing portal
	// sessions (ADR 2026-08-11): loop-console creates the Stripe customer and is
	// the only issuer, so no Stripe key lives on the CLI and deploy path.
	// The plan shown is the plan enforced: billing reads it through the same
	// store every plan gate uses (sc.PlanTierStore, set by
	// wireCostEnforcement when the database is up), not through its own query.
	billingHandler := billinghttp.NewBillingHandler(sc.PlanTierStore, store.NewSubscriptionStore(d))
	if w.dbDeps != nil && w.dbDeps.PlanLimiter != nil {
		billingHandler.WithCostSource(store.NewSQLCostStore(d))
	}
	if w.dbDeps != nil && w.dbDeps.PlanLimits != nil {
		billingHandler.WithStanding(w.dbDeps.PlanLimits)
	}
	sc.BillingHandler = billingHandler
	// One team store serves the team admin endpoints and the /whoami lookup.
	teamStore := &store.PostgresTeamStore{DB: d}
	// An address with no user yet is invited, and every seat is taken in the
	// transaction that writes it (loop-console#880).
	sc.TeamHandler = teamshttp.NewTeamHandler(teamStore).WithInvites(teamStore).
		WithSeatLimit(seatCheck(w), w.cfg.BillingUpgradeURL)
	sc.AuthUserLookup = teamStore
	sc.ActiveTeamStore = store.NewPostgresActiveTeamStore(d)
	sc.AuditHandler = audithttp.NewAuditHandler(&store.PostgresAuditStore{DB: d})
	// The soft-deletion cycle (DELETE /tenants/{id}, restore):
	// the router registers those routes only when this store is set (B-117).
	sc.TenantDeletionStore = store.NewTenantDeletionStoreSqlc(d)
	sc.TenantDeletionGracePeriod = w.cfg.TenantDeletionGracePeriod
	sc.AuditWriter = newAuditWriter(func(ctx context.Context, e store.AuditEntry) error {
		return store.WriteAuditLog(ctx, d, e)
	}, w.logger)
}

// newAuditWriter persists the audit records the audit middleware and the admin
// cell pin emit. It runs detached from the request (the record is written after
// the response), so it builds its own context — scoped to the tenant the record
// is attributed to: audit_log is fail-closed under Row Level Security, and an
// unscoped write is refused. Both callers attribute the record to a tenant they
// authorized: the caller's own, or the one an admin-authenticated pin moved.
func newAuditWriter(write func(context.Context, store.AuditEntry) error, logger *slog.Logger) func(tenantID, action, actor, resourceType, resourceID, correlationID string, metadata map[string]any) {
	return func(tenantID, action, actor, resourceType, resourceID, correlationID string, metadata map[string]any) {
		entry := store.AuditEntry{
			TenantID: tenantID, Action: action, Actor: actor,
			ResourceType: resourceType, ResourceID: resourceID,
			CorrelationID: correlationID, Metadata: metadata,
		}
		if err := write(dbtx.WithTenantScope(context.Background(), tenantID), entry); err != nil {
			logger.Warn("audit write failed", "error", err, "tenant_id", tenantID, "action", action)
		}
	}
}

// wireAdmin wires the admin surface: tenant eviction, the cell pin (the only
// path that moves a tenant; it also patches the Tenant CR so the operator
// re-emits the ArgoCD destination), and the read-only release inspector.
//
// All three act on a tenant the caller does not belong to — an admin call is
// authorized by service auth and carries no tenant scope — so they run on the
// cross-tenant pool. Over the request pool fail-closed RLS hides every row:
// eviction matched and deleted nothing while the cluster side was torn down,
// the pin found no tenant and could not count the target cell, and the
// inspector found no release.
func wireAdmin(sc *server.Config, w serverWiring) {
	if w.crossTenant == nil {
		return
	}
	sc.Admin.Evictor = buildAdminEvictor(w.cfg, w.crossTenant)
	pinner := newAdminCellPinner(w.crossTenant)
	if mgmt := buildMgmtDynamicClient(w.cfg, w.logger); mgmt != nil {
		pinner = pinner.WithTenantCRPatcher(placementadapter.NewTenantCRCellPatcher(mgmt, "loop-runtime-system"))
	}
	sc.Admin.Pinner = pinner
	sc.Admin.ReleaseInspector = newAdminReleaseInspector(w.crossTenant)
	// A team's deletion request is recorded against the Account's billing, which the request's
	// tenant scope cannot see (#2002).
	sc.TenantDeletionScheduler = newTenantDeletionScheduler(w.crossTenant)
}

// newTenantDeletionScheduler records a team's deletion request against its Account's billing:
// the Account's other teams and its subscription, which the request's tenant scope cannot see
// (#2002).
func newTenantDeletionScheduler(crossTenant db.DBTX) *store.TenantDeletionSchedulerSqlc {
	return store.NewTenantDeletionSchedulerSqlc(crossTenant)
}

// newAdminCellPinner builds the database half of the pin. It reads the tenant
// and counts the target cell's tenants across every tenant placed there.
func newAdminCellPinner(crossTenant db.DBTX) *placement.CellPinner {
	return placement.NewCellPinner(&store.PostgresCellStore{DB: crossTenant})
}

// newAdminReleaseInspector reads a release by id, whatever its tenant, and the
// audit rows of that tenant. The build store is nil on purpose: workflow_id
// degrades to null, as when the workflow CR was reaped. It is read-only, so the
// no-op event store never receives an emit.
func newAdminReleaseInspector(crossTenant db.DBTX) release.ReleaseInspector {
	return release.NewReleaseInspector(
		store.NewReleaseStoreSqlc(crossTenant),
		&store.PostgresAuditStore{DB: crossTenant},
		nil,
	)
}

// wirePGPoolGate installs the pool admission gate: the PGPoolBreaker, with
// hysteresis, decides — an instantaneous percentage per request oscillated
// around the cut-off line (B-054).
func wirePGPoolGate(sc *server.Config, w serverWiring) {
	if w.dbAdapter == nil {
		return
	}
	gate := admission.NewPGPoolBreaker(w.dbAdapter.Pool, admission.DefaultBreakerConfig(w.cfg.DBMaxConns), w.logger)
	gate.Start(w.shutdownCtx)
	go func() {
		<-w.shutdownCtx.Done()
		gate.Stop()
	}()
	sc.Guards.PGPoolGate = gate
	w.logger.Info("pg pool gate enabled",
		"high_water", 0.90, "low_water", 0.75, "max_conns", w.cfg.DBMaxConns)
}

// wirePreviews wires /api/v1/projects/{project}/previews. The service (CR +
// DB dual write, build submission) needs the orchestrator; without it, or if
// it fails to build, the handler serves read-only. The CR phase lookup shows
// the operator-observed status, and the project checker answers 404
// PROJECT_NOT_FOUND for a project that does not exist.
func wirePreviews(sc *server.Config, w serverWiring) {
	d := w.dbAdapter
	if d == nil {
		return
	}
	previewStore := store.NewPostgresPreviewStore(d, d)
	sc.PreviewHandler = previewroutes.
		NewPreviewHandler(previewStore, newPreviewService(w, previewStore), w.logger).
		WithPhaseLookup(w.k8sDeps.PreviewCRMgr).
		WithProjectChecker(&store.PostgresProjectStore{DB: d})
}

// newPreviewService returns the service as the route's interface and returns
// an untyped nil when there is none: a nil *PreviewService inside the
// interface would pass the handler's `service == nil` guard and be called.
func newPreviewService(w serverWiring, previewStore *store.PostgresPreviewStore) previewroutes.PreviewService {
	if w.orchDeps == nil || w.orchDeps.Orchestrator == nil || w.stores == nil {
		return nil
	}
	ps, err := previewsvc.NewPreviewService(previewsvc.PreviewServiceDeps{
		Store:               previewStore,
		Builds:              w.orchDeps.Orchestrator,
		BuildApps:           &previewadapter.PreviewAppsLookupAdapter{Builds: w.stores.BuildStore},
		BaseDomain:          w.cfg.BaseDomain,
		PreviewPublicDomain: w.cfg.PreviewPublicDomain,
		Logger:              w.logger,
		SlotStore:           w.stores.PreviewSlotStore,
		EnvTargets:          w.stores.EnvTargetStore,
	})
	if err != nil {
		w.logger.Error("preview service init failed (read-only mode)", "error", err)
		return nil
	}
	return ps
}

// wirePlacement wires tenant provisioning — the cell placement engine
// (round-robin under the advisory-lock serializer) and the bootstrap store
// that writes inside its transaction — and the cell discovery health check.
//
// Provisioning runs on the cross-tenant pool, not the request pool. Placement
// counts every cell's tenants, and bootstrap writes a tenant that does not
// exist yet, so no tenant scope can be set; under fail-closed RLS (migration
// 000062) the request role would count zero tenants per cell and be refused
// the tenant INSERT.
func wirePlacement(sc *server.Config, w serverWiring) {
	if w.crossTenant == nil {
		return
	}
	sc.BootstrapStore = &store.PostgresBootstrapStore{DB: w.crossTenant}
	if !w.cfg.HasDeliveryPlane() {
		// No cell to place on: tenants are recorded unplaced, under the same lock (#1912).
		sc.CellPlacement = placement.NewUnplacedEngine(placement.NewAdvisoryLockSerializer(w.crossTenant.Pool))
		return
	}
	capacity := w.capacity
	if capacity == nil {
		capacity = newCellCapacity(w.shutdownCtx, w.cfg, w.crossTenant, w.logger)
	}
	sc.CellPlacement = capacity.WithRouter(w.cellRouter)
	if checker, ok := w.cellRouter.(healthhttp.CellDiscoveryChecker); ok {
		sc.CellDiscovery = checker
	}
}

// sbomBucket is where the SBOM download link points: the bucket the build
// uploads SBOMs to, not the source bucket.
func sbomBucket(cfg config.Config) string {
	return argo.SBOMBucket(cfg.StaticAssetsBucket)
}

// toSBOMObjectReader returns the configured object store when it can read
// objects back, else nil. With nil the SBOM endpoint serves metadata and no
// download.
func toSBOMObjectReader(stores *StoreDeps) buildshttp.SBOMObjectReader {
	if stores == nil {
		return nil
	}
	if r, ok := stores.ObjUploader.(buildshttp.SBOMObjectReader); ok {
		return r
	}
	return nil
}

// tenantCellResolver keeps a nil store a nil interface, so the route sees no resolver
// rather than one that panics on its first call.
func tenantCellResolver(s *store.PostgresCellStore) projectshttp.TenantCellResolver {
	if s == nil {
		return nil
	}
	return s
}

// planUsage counts builds and seats in the database and environments in the
// tenant's environment list, where an environment exists from its creation.
type planUsage struct {
	*store.PostgresPlanUsageStore
	environments environments.PlanUsage
}

func (u planUsage) EnvironmentsBeyondProduction(ctx context.Context, tenantID, project string) (int, error) {
	return u.environments.EnvironmentsBeyondProduction(ctx, tenantID, project)
}

// seatCheck holds a team to its plan's seat limit; nil, no check, without a
// plan limiter (no database).
func seatCheck(w serverWiring) teams.SeatCheck {
	if w.dbDeps == nil || w.dbDeps.PlanLimiter == nil {
		return nil
	}
	limiter := w.dbDeps.PlanLimiter
	return func(ctx context.Context, tenantID string, inUse int) (enforcement.LimitResult, error) {
		return limiter.CheckUsage(ctx, tenantID, "seats", func(context.Context, string) (int, error) { return inUse, nil })
	}
}
