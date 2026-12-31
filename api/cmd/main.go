// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package main is the entrypoint for the LoopRuntime API server.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/environments"
	"github.com/getloopscale/loop-runtime/api/internal/health/healthhttp"
	"github.com/getloopscale/loop-runtime/api/internal/secrets"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"

	"github.com/getloopscale/loop-runtime/api/internal/builds/buildsadapter"
	"github.com/getloopscale/loop-runtime/api/internal/builds/buildshttp"
	"github.com/getloopscale/loop-runtime/api/internal/release/promotehttp"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"

	"github.com/getloopscale/loop-runtime/pkg/logging"

	"github.com/getloopscale/loop-runtime/api/internal/builds/admission"
	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/domains/domainshttp"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/middleware/clientip"
	"github.com/getloopscale/loop-runtime/api/internal/middleware/policy"
	ratelimit "github.com/getloopscale/loop-runtime/api/internal/middleware/ratelimit"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	"github.com/getloopscale/loop-runtime/api/internal/server"
	"github.com/getloopscale/loop-runtime/api/internal/tenantregistry"
	"github.com/getloopscale/loop-runtime/api/internal/tracing"

	"k8s.io/klog/v2"
)

func main() {
	// CI runs the source path inside the final image (sourcearchive.SelfCheck).
	if code, handled := sourcearchive.RunSelfCheck("loop-runtime-api", os.Args[1:], os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}
	silenceKlog()

	logger := logging.NewLogger("api")
	slog.SetDefault(logger)

	cfg := config.Load()
	if err := cfg.Validate(); err != nil {
		logger.Error("configuration validation failed", "error", err)
		os.Exit(1)
	}

	tracingShutdown, err := tracing.Init(context.Background(), "loop-runtime-api", tracing.Options{Enabled: cfg.TracingEnabled, Endpoint: cfg.OTelEndpoint, Environment: cfg.Env})
	if err != nil {
		logger.Warn("tracing disabled", "error", err)
	} else {
		defer func() {
			if err := tracingShutdown(context.Background()); err != nil {
				logger.Error("tracing shutdown failed", "error", err)
			}
		}()
	}

	startPprofServer(cfg, logger)

	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	defer shutdownCancel()

	if err := validateProductionEnv(cfg, logger); err != nil {
		os.Exit(1)
	}

	httpTransport := &http.Transport{
		MaxIdleConns: 100, MaxIdleConnsPerHost: 10, IdleConnTimeout: 90 * time.Second,
	}

	authDeps := setupAuth(logger)

	k8sDeps, err := setupK8s(cfg, logger)
	if err != nil {
		logger.Error("failed to create K8s managers", "error", err)
		os.Exit(1)
	}
	// Environments are created through one path, which needs the database to register an
	// environment of a cell that delivers by operator: the creator and the ensurer are built
	// once the database is up, or without it when there is none.
	cellDeliveries, err := newCellDeliveryReader(cfg)
	if err != nil {
		logger.Error("failed to create the cell delivery reader", "error", err)
		os.Exit(1)
	}
	var envCreator *environments.DeliveryRegistration
	var envEnsurer *environments.EnvironmentEnsurer

	dbDeps, err := setupDatabase(cfg, logger)
	if err != nil {
		logDatabaseSetupFailure(err, logger)
		os.Exit(1)
	}
	var dbAdapter *db.PgxAdapter
	if dbDeps != nil {
		dbAdapter = dbDeps.DBAdapter
		defer dbAdapter.Close()
		defer dbDeps.PoolCollector.Stop()
	}

	// WS.1: Track service auth secret age for rotation alerting.
	secretAgeCollector := metrics.NewSecretAgeCollector(cfg.ServiceAuthSecretCreatedAt, logger)
	secretAgeCollector.Start(context.Background())
	defer secretAgeCollector.Stop()

	// Trusted-proxy CIDRs from env (Cloudflare egress in production; empty
	// in dev so X-Forwarded-For is never honored). One policy for every
	// consumer of the client IP: the edge rate limit and the auth audit
	// throttle key on the same address.
	trustedProxyCIDRs := clientip.ParseTrustedProxyCIDRs(cfg.TrustedProxyCIDRs)
	logger.Info("trusted proxy CIDRs loaded", "count", len(trustedProxyCIDRs))

	// T1.3 (Wave 1 Phase A.4): the auth failure auditor persists auth
	// rejections to audit_log, so it is built AFTER setupDatabase; nil when
	// dbAdapter is unavailable. It completes the authentication config read
	// in setupAuth, and the Authenticator is built once from both.
	authDeps.Config.Auditor = buildAuthFailureAuditor(dbAdapter, logger, clientip.NewResolver(trustedProxyCIDRs))
	authenticator := auth.NewAuthenticator(authDeps.Config)

	var stores *StoreDeps

	var bgStores *StoreDeps

	var bgAdapter *db.PgxAdapter
	var tenantRegistry *tenantregistry.AWS
	var cellCapacity *placement.RoundRobinEngine
	var workflows *WorkflowDeps
	var orchDeps *OrchestratorDeps
	var ghDeps *GitHubDeps
	// T2.5 wire-up (plan 2026-06-10-j22-openbao-transit-eso-sync v1.2):
	// construct the OpenBao transit client BEFORE setupStores so the
	// secret store boots with vault-backed dispatch. Returns nil when
	// CryptoMode != "transit" (legacy AES/plaintext path). D6 ADR
	// fail-loud: construction failure here is fatal — operator MUST
	// fix the config before the API binds. config.Validate() already
	// caught missing env vars; reaching here with a vault.Transit error
	// means the constructor itself failed (bad URL, SPKI parse error).
	transit, terr := setupTransitClient(cfg, logger)
	if terr != nil {
		logger.Error("openbao transit client constructor failed", "error", terr)
		os.Exit(1)
	}
	if dbAdapter != nil {
		stores, err = setupStores(dbAdapter, cfg, transit, logger)
		if err != nil {
			logger.Error("failed to setup stores", "error", err)
			os.Exit(1)
		}
		if cfg.HasDeliveryPlane() {
			k8sDeps.SecretK8sSync = setupSecretK8sSync(cfg, stores.CellStore, logger)
		}
		// The background loops do NOT use the request pool. That pool is
		// deliberately unable to see another tenant (AssertRequestPoolIsolated
		// refuses to boot if it can), and sweeping across tenants is exactly
		// their job — over that pool, every sweep would read and delete
		// NOTHING, with no error and no log. See setup_background_database.go.
		bgAdapter, err = setupBackgroundDatabase(cfg, logger)
		if err != nil {
			logger.Error("failed to connect the background database pool", "error", err)
			os.Exit(1)
		}
		defer bgAdapter.Close()
		if err := startCellGateway(shutdownCtx, cfg, bgAdapter, logger); err != nil {
			logger.Error("failed to start the cell gateway", "error", err)
			os.Exit(1)
		}
		bgStores, err = setupStores(bgAdapter, cfg, transit, logger)
		if err != nil {
			logger.Error("failed to setup background stores", "error", err)
			os.Exit(1)
		}
		// The project cap is PER ACCOUNT and counts across the Account's tenants.
		// The request pool sees one tenant since migration 000062, so both
		// project-creating stores (this API store and the orchestrator's deploy
		// store) count through the background pool. Measured: an account with 2
		// tenants and 1 project each read 1 through the request pool and 2
		// through loop_runtime_worker. See internal/db/store/project_wrapper.go.
		wireCrossTenantLookups(dbDeps, bgAdapter)
		wirePlanEnforcement(dbDeps, bgAdapter, cfg.BillingStanding, logger)
		envCreator = newEnvironmentCreator(cfg, k8sDeps, cellDeliveries, dbAdapter, dbDeps.PlanLimits)
		envEnsurer = newEnvironmentEnsurer(cfg, k8sDeps, envCreator, logger)
		projectCap := newProjectCapEnforcement(dbDeps.PlanLimiter, bgAdapter)
		wireProjectCap(dbDeps.PostgresProjects, projectCap)
		// An install without a delivery plane (#1912) has no Argo, no Gitea and no cell: it
		// builds no workflow client, orchestrator or GitHub integration, and its delivery routes
		// answer 409 NO_DELIVERY_PLANE.
		if cfg.HasDeliveryPlane() {
			workflows, err = setupWorkflows(cfg, httpTransport, logger)
			if err != nil {
				logger.Error("failed to setup workflows", "error", err)
				os.Exit(1)
			}
			// One measure of the cells for placement and for the admission of every
			// deploy and scale (#1027).
			cellCapacity = newCellCapacity(shutdownCtx, cfg, bgAdapter, logger)
			// One set of tenant registry clients for the whole process: one caller identity read
			// and one session cache per tenant, shared by builds, image checks and cleanup.
			tenantRegistry = setupTenantRegistry(shutdownCtx, cfg, logger)
			orchDeps = setupOrchestrator(dbAdapter, stores, workflows, cfg, httpTransport, logger, projectCap, envEnsurer,
				deployEnvironmentSecrets(k8sDeps, logger), promotionAppExposer(k8sDeps), promotionSecretResyncer(stores, k8sDeps, logger), projectDeleteEnvironments(k8sDeps),
				newRepositoryStore(bgAdapter), setupTenantRepositories(cfg, tenantRegistry, logger), tenantRegistry,
				environmentRetirement(bgAdapter, k8sDeps))
			buildQuota := newPushBuildQuota(planStanding(dbDeps), dbDeps.PlanLimiter, store.NewPostgresPlanUsageStore(dbAdapter.Pool).BuildsThisMonth, cfg.BillingUpgradeURL)
			if orchDeps != nil && orchDeps.ReleaseScaler != nil && cellCapacity != nil {
				orchDeps.ReleaseScaler.Capacity = cellCapacity
			}
			var ghErr error
			ghDeps, ghErr = setupGitHub(dbAdapter, bgAdapter, stores, orchDeps.Orchestrator, k8sDeps, cfg, buildQuota, shutdownCtx, logger)
			if ghErr != nil {
				logger.Error("configuration validation failed", "error", ghErr)
				os.Exit(1)
			}
		} else {
			logger.Info("delivery plane: none, no build cluster and no cell; delivery routes answer 409 NO_DELIVERY_PLANE",
				"env", config.DeliveryPlaneEnv)
		}
	}
	if envCreator == nil {
		envCreator = newEnvironmentCreator(cfg, k8sDeps, cellDeliveries, nil, nil)
		envEnsurer = newEnvironmentEnsurer(cfg, k8sDeps, envCreator, logger)
	}

	// Plan J-17 T1.3 — start the Argo step watcher in a background
	// goroutine so build.step.* events flow into the SSE journal as the
	// build progresses. Non-fatal if the build cluster is unreachable
	// (e.g., local dev without all clusters up); the watcher logs and
	// disables itself. Cancelled with shutdownCtx on graceful stop.
	if stores != nil && cfg.HasDeliveryPlane() {
		startArgoStepWatcher(shutdownCtx, cfg, stores.PgEventStore, logger)
	}

	// CHG-2026-04-30-DELETE-SINGLE-CELL: cellRouter is always DynamicRouter
	// when DB + workflows are wired. The previous PassthroughRouter pre-wire
	// was an artifact of single-cell mode; in startup paths where the router
	// is not yet built (test stubs without DB), routes that need cells get
	// a nil router and must handle it.
	var bgWg sync.WaitGroup
	var cellRouter placement.Router
	var cellStore *store.PostgresCellStore
	var domainHandler *domainshttp.DomainHandler

	if dbAdapter != nil && bgStores != nil && !bootsCellRouter(cfg) {
		startLoopsElection(shutdownCtx, &bgWg, cfg, bgAdapter, logger, func(loopsCtx context.Context) {
			startHousekeepingLoops(loopsCtx, &bgWg, bgAdapter, bgStores, logger)
		})
	}
	if dbAdapter != nil && stores != nil && workflows != nil && bootsCellRouter(cfg) {
		cellRouter = setupCellRouter(cfg, shutdownCtx, &bgWg, logger)
		cellStore = &store.PostgresCellStore{DB: dbAdapter}

		dh, cfZoneClient := setupDomains(stores, cfg, logger)
		domainHandler = dh
		readinessSource := setupReadinessSource(cfg, logger)
		imageSizeCap := setupImageSizeCap(cfg, tenantRegistry, bgAdapter, logger)

		startLoopsElection(shutdownCtx, &bgWg, cfg, bgAdapter, logger, func(loopsCtx context.Context) {
			startLeaderLoops(loopsCtx, &bgWg,
				bgAdapter, bgStores, workflows, orchDeps, k8sDeps, cellRouter,
				cfZoneClient, readinessSource, imageSizeCap, cellCapacity, cfg, logger)
		})
	}
	if ghDeps != nil && ghDeps.WebhookWorkers != nil {
		bgWg.Go(ghDeps.WebhookWorkers.Wait)
	}
	defer waitForBackgroundGoroutines(&bgWg, logger)

	buildHandler := setupBuildHandler(bgAdapter, orchDeps, cellStore, cfg, shutdownCtx, logger)
	if buildHandler != nil && cellCapacity != nil {
		buildHandler = buildHandler.WithCapacityCheck(&buildsadapter.DeployCapacityCheck{Capacity: cellCapacity, LeanResources: cfg.LeanResources})
	}

	// The same ensurer serves deploy and project creation (and promote,
	// wired in setupOrchestrator). The build handler exists only with the
	// orchestrator, i.e. with a database.
	var projectEnvEnsurer promotehttp.EnvironmentEnsurer
	if buildHandler != nil && envCreator != nil {
		buildHandler = buildHandler.WithDeliveryRoutes(envCreator)
	}
	if buildHandler != nil && envEnsurer != nil {
		buildHandler = buildHandler.WithEnvironmentEnsurer(envEnsurer)
		projectEnvEnsurer = envEnsurer
		logger.Info("env ensurer wired: deploy --env, project create and promote --to create missing environments")
	}

	buildHandler = withSecretResyncer(buildHandler, stores, k8sDeps, logger)

	// The cell router knows each cell's spec.scope.argocd: Argo CD and Gitea count while one
	// has it (#1921). Without a router (no database, or no delivery plane) they keep counting.
	var argo argoCDScope
	if scope, ok := cellRouter.(argoCDScope); ok {
		argo = scope
	}
	healthServices := setupHealthServices(cfg, workflows, argo)
	// Every replica checks the deploy path's dependencies for its own deploy routes (#1016).
	deployDependencies := healthhttp.NewDependencyMonitor(healthServices...)
	go deployDependencies.Start(shutdownCtx)

	// Per signed-in identity (#416). Sized from staging traffic on 2026-12-10:
	// the busiest legitimate identity, one user opening console screens in two
	// tabs, made 161 API reads in a rolling minute, and the journeys at most 15
	// mutations. Each budget is at least 5 times that (1,000 reads is 6.2x, 120
	// writes is 8x) and still bounds a runaway client.
	//
	// The replicas share the counts through the platform's Valkey when
	// LOOP_RUNTIME_RATE_LIMIT_STORE_ADDR names it (#430); otherwise each
	// replica admits the whole budget on its own.
	rateLimitCounters, err := setupRateLimitCounters(logger)
	if err != nil {
		logger.Error("rate limit store misconfigured", "error", err)
		os.Exit(1)
	}
	rateLimiter := ratelimit.NewIdentityRateLimiter(ratelimit.IdentityRateLimitConfig{
		Read:     ratelimit.Budget{Limit: 1000, Window: time.Minute},
		Write:    ratelimit.Budget{Limit: 120, Window: time.Minute},
		Counters: rateLimitCounters,
	})

	// T2.4 of deep-review-remediation-plan + ADR D4 — pre-auth IP rate limit.
	// Trusted-proxy CIDRs from env (Cloudflare egress in production; empty
	// in dev so X-Forwarded-For is never honored). 120/min/IP, counting only
	// requests with no credential or a refused one (#416): a signed-in client
	// spends its identity's budget instead.
	ipRateLimiter := ratelimit.NewIPRateLimiter(ratelimit.IPRateLimitConfig{
		Limit:             120,
		Window:            1 * time.Minute,
		TrustedProxyCIDRs: trustedProxyCIDRs,
		Counters:          rateLimitCounters,
	})

	srvCfg := buildServerConfig(serverWiring{
		cfg: cfg, dbAdapter: dbAdapter, crossTenant: bgAdapter, dbDeps: dbDeps, stores: stores,
		orchDeps: orchDeps, ghDeps: ghDeps, k8sDeps: k8sDeps, envCreator: envCreator,
		cellRouter: cellRouter, cellStore: cellStore, capacity: cellCapacity,
		domainHandler: domainHandler, buildHandler: buildHandler,
		healthServices: healthServices, deployDependencies: deployDependencies, tokenValidator: authDeps.TokenValidator,
		rateLimiter: rateLimiter, shutdownCtx: shutdownCtx, shutdownCancel: shutdownCancel,
		logger: logger,
	})
	srvCfg.Guards.IPRateLimit = ipRateLimiter
	srvCfg.Auth = authenticator
	srvCfg.Admin.APIEnabled = os.Getenv("LOOP_RUNTIME_ADMIN_API") == "true"
	srvCfg.Maintenance = policy.ParseMaintenanceSetting(os.Getenv("LOOP_RUNTIME_MAINTENANCE_MODE"))

	// M3 of qa-readiness-roadmap-2026-06-23 — J11D7 LOCKED ADR:
	// per-(tenant, domain) rate-limit for POST /api/v1/domains/{domain}/verify
	// (1 reverify per 30 seconds). Composition over duplication: VerifyRateLimiter
	// wraps RateLimiter internally — see plan m3-verify-rate-limit-middleware
	// ADR D1.
	verifyRateLimiter := ratelimit.NewSharedVerifyRateLimiter(1, 30*time.Second, rateLimitCounters)
	srvCfg.Guards.VerifyRateLimiter = verifyRateLimiter

	srvCfg.Secrets.FetchHandler = newSecretFetchBroker(cfg, transit, dbAdapter, bgAdapter, stores, logger)
	srvCfg.EdgeRoute = newEdgeRoute(cfg, bgAdapter, shutdownCtx, &bgWg, logger)
	srvCfg.PlanLimits = newPlanLimits(cfg, bgAdapter, logger)
	srvCfg.PlatformEvents = newPlatformEvents(cfg, bgAdapter, logger)
	srvCfg.TenantProvisioning = newTenantProvisioning(cfg, bgAdapter, srvCfg.CellPlacement, k8sDeps.TenantCRMgr, srvCfg.PlanTierStore, logger)
	srvCfg.Artifacts = setupArtifacts(cfg, newArtifactDeps(dbAdapter, bgAdapter, stores), logger)
	// T4.1 of plan 2026-06-09-m2-operator-canonical-fix v1.4: ADR D4 —
	// every project gets a `production` env auto-created on POST
	// /api/v1/projects. Same EnvironmentEnsurer that powers loop-runtime deploy
	// --env <novo> (T2.2 D5); zero new infrastructure. nil-safe — when
	// projectEnvEnsurer is nil (k8sDeps unavailable or test boot), the
	// project Create handler falls back to pre-T4.1 behavior.
	srvCfg.ProjectEnvEnsurer = projectEnvEnsurer

	if err := server.Run(srvCfg); err != nil {
		logger.Error("server failed", "error", err)
		os.Exit(1)
	}
}

func silenceKlog() {
	klogFlags := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(klogFlags)
	_ = klogFlags.Set("logtostderr", "false")
	_ = klogFlags.Set("stderrthreshold", "FATAL")
}

// setupBuildHandler builds the build route handler. crossTenant is the
// background pool: the admission gate counts every tenant's builds on a cell.
func setupBuildHandler(
	crossTenant *db.PgxAdapter, orchDeps *OrchestratorDeps, cellStore *store.PostgresCellStore,
	cfg config.Config, shutdownCtx context.Context, logger *slog.Logger,
) *buildshttp.BuildHandler {
	if orchDeps == nil {
		return nil
	}
	buildHandler := buildshttp.NewBuildHandler(orchDeps.BuildOrchestrator, logger)
	if orchDeps.ReleaseStatuses != nil {
		buildHandler = buildHandler.WithReleaseStatuses(orchDeps.ReleaseStatuses)
	}
	if orchDeps.DeployFailures != nil {
		buildHandler = buildHandler.WithDeployFailures(orchDeps.DeployFailures)
	}
	if crossTenant == nil {
		return buildHandler
	}
	querier := newAdmissionQuerier(crossTenant)
	admissionCfg := admission.DefaultConfig()
	if cfg.MaxConcurrentBuildsPerCell > 0 {
		admissionCfg.MaxConcurrentPerCell = cfg.MaxConcurrentBuildsPerCell
	}
	if cfg.MaxConcurrentBuildsPerTenant > 0 {
		admissionCfg.MaxConcurrentPerTenant = cfg.MaxConcurrentBuildsPerTenant
	}
	gate := admission.NewBuildGate(querier, admissionCfg, cfg.AdmissionControl)
	buildHandler = buildHandler.WithAdmission(admission.NewRouteAdapter(gate), cellStore)
	if cfg.AdmissionControl {
		logger.Info("build admission gate enabled",
			"max_per_cell", admissionCfg.MaxConcurrentPerCell,
			"max_per_tenant", admissionCfg.MaxConcurrentPerTenant)
	}
	// B-054: the Postgres pool breaker used to be built HERE and never consulted — it protects
	// the whole API, not the builds handler, and building it at this point left it trapped in a
	// function that returns only the handler. It moved to `setup_server.go`, where the server
	// config is assembled and where it can be handed to the middleware that decides.
	return buildHandler
}

// newAdmissionQuerier reads the active builds the admission gate counts. The
// per-cell cap spans every tenant placed on the cell, so it reads through the
// cross-tenant pool: over the request pool, scoped to the caller, it would count
// the caller's builds alone and the cap would never engage.
func newAdmissionQuerier(crossTenant db.DBTX) *buildsadapter.BuildStoreAdmissionQuerier {
	return &buildsadapter.BuildStoreAdmissionQuerier{Store: store.NewBuildStoreSqlc(crossTenant)}
}

// leaseHolder names this process in the leader lease: the pod name Kubernetes
// puts in HOSTNAME, or the OS hostname outside it.
func leaseHolder() string {
	if n := os.Getenv("HOSTNAME"); n != "" {
		return n
	}
	if n, err := os.Hostname(); err == nil {
		return n
	}
	return "loop-runtime-api"
}

// validateProductionEnv refuses to boot a production API without the secrets
// the deploy path cannot work without.
func validateProductionEnv(cfg config.Config, logger *slog.Logger) error {
	if !cfg.IsProduction() {
		return nil
	}
	if !cfg.HasDeliveryPlane() {
		// No Argo calls back and no Gitea holds GitOps where there is no delivery plane.
		return server.ValidateProductionEnv(logger, map[string]string{"DATABASE_URL": os.Getenv("DATABASE_URL")})
	}
	return server.ValidateProductionEnv(logger, map[string]string{
		"DATABASE_URL":                      os.Getenv("DATABASE_URL"),
		"LOOP_RUNTIME_ARGO_CALLBACK_SECRET": os.Getenv("LOOP_RUNTIME_ARGO_CALLBACK_SECRET"),
		"GITEA_TOKEN":                       cfg.GiteaToken,
		"ARGOCD_TOKEN":                      cfg.ArgocdToken,
	})
}

// logDatabaseSetupFailure names the two failures apart: "failed to connect"
// sent whoever forgot DATABASE_URL to look at the network.
func logDatabaseSetupFailure(err error, logger *slog.Logger) {
	if errors.Is(err, ErrDatabaseURLNotSet) {
		logger.Error("database not configured", "error", err)
		return
	}
	logger.Error("failed to connect to database", "error", err)
}

// withSecretResyncer makes a deploy repopulate the tenant's ExternalSecrets
// after the env ensurer, closing the set-secret-before-first-deploy race. It
// needs a value-returning secret store and the workload secret syncer used by
// POST /api/v1/secrets.
func withSecretResyncer(h *buildshttp.BuildHandler, stores *StoreDeps, k8sDeps *K8sDeps, logger *slog.Logger) *buildshttp.BuildHandler {
	resyncer := newSecretResyncer(stores, k8sDeps, logger)
	if h == nil || resyncer == nil {
		return h
	}
	logger.Info("secret resyncer wired: deploy repopulates ExternalSecrets after the env ensurer")
	return h.WithSecretResyncer(resyncer)
}

// newSecretResyncer returns nil without a secret store or a workload syncer.
func newSecretResyncer(stores *StoreDeps, k8sDeps *K8sDeps, logger *slog.Logger) *secrets.SecretResyncer {
	if stores == nil || k8sDeps == nil || k8sDeps.SecretK8sSync == nil {
		return nil
	}
	return &secrets.SecretResyncer{Store: stores.PgSecretStore, K8s: k8sDeps.SecretK8sSync, Logger: logger}
}
