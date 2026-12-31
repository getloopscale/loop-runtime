// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package server

import (
	"context"
	"errors"
	"github.com/getloopscale/loop-runtime/api/internal/projects/projectshttp"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/auth/authhttp"
	"github.com/getloopscale/loop-runtime/api/internal/billing/standing"
	"github.com/getloopscale/loop-runtime/api/internal/bootstrap"
	"github.com/getloopscale/loop-runtime/api/internal/builds/buildshttp"
	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/environments/environmentshttp"
	"github.com/getloopscale/loop-runtime/api/internal/environments/pausehttp"
	"github.com/getloopscale/loop-runtime/api/internal/logs/logshttp"
	"github.com/getloopscale/loop-runtime/api/internal/placement/placementhttp"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/projectmetrics/projectmetricshttp"
	"github.com/getloopscale/loop-runtime/api/internal/release/argocdhttp"
	"github.com/getloopscale/loop-runtime/api/internal/release/promotehttp"
	"github.com/getloopscale/loop-runtime/api/internal/release/releasehttp"
	"github.com/getloopscale/loop-runtime/api/internal/release/rollbackhttp"
	"github.com/getloopscale/loop-runtime/api/internal/status/statushttp"
	"github.com/getloopscale/loop-runtime/api/internal/teams/teamshttp"
	"github.com/getloopscale/loop-runtime/api/internal/tenants/tenantshttp"
	"github.com/getloopscale/loop-runtime/api/internal/timeline/timelinehttp"

	"github.com/getloopscale/loop-runtime/api/internal/release"

	// Aliased because `routes/metrics` (the proxy route family, imported above)
	// already takes the name `metrics` in this file. Same collision as
	// `routes/source` vs `internal/source`, resolved the same way.
	"github.com/getloopscale/loop-runtime/api/internal/artifacts/artifactshttp"
	"github.com/getloopscale/loop-runtime/api/internal/audit/audithttp"
	"github.com/getloopscale/loop-runtime/api/internal/billing/billinghttp"
	"github.com/getloopscale/loop-runtime/api/internal/domains/domainshttp"
	"github.com/getloopscale/loop-runtime/api/internal/health/healthhttp"
	"github.com/getloopscale/loop-runtime/api/internal/integrations/integrationshttp"
	appmetrics "github.com/getloopscale/loop-runtime/api/internal/metrics"
	mwaudit "github.com/getloopscale/loop-runtime/api/internal/middleware/audit"
	mwauth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	policy "github.com/getloopscale/loop-runtime/api/internal/middleware/policy"
	ratelimit "github.com/getloopscale/loop-runtime/api/internal/middleware/ratelimit"
	"github.com/getloopscale/loop-runtime/api/internal/preview/previewhttp"
	"github.com/getloopscale/loop-runtime/api/internal/repositories/repositorieshttp"
	"github.com/getloopscale/loop-runtime/api/internal/scaling/scalinghttp"
	"github.com/getloopscale/loop-runtime/api/internal/secrets/secretshttp"
	"github.com/getloopscale/loop-runtime/api/internal/source"
	sourceroutes "github.com/getloopscale/loop-runtime/api/internal/source/sourcehttp"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
	"github.com/getloopscale/loop-runtime/api/internal/sse"
	"github.com/getloopscale/loop-runtime/api/internal/surfaces"
	pkgdomain "github.com/getloopscale/loop-runtime/pkg/domain"
	"github.com/getloopscale/loop-runtime/pkg/enforcement"
	pkglogging "github.com/getloopscale/loop-runtime/pkg/logging"
)

// Config holds the server configuration.
type Config struct {
	Port        string
	MetricsPort string
	Logger      *slog.Logger
	// ContextLogger is the request-scoped enriched logger factory used by
	// the RequestLogger middleware. When set, every HTTP handler can call
	// `pkglogging.LoggerFromContext(r.Context())` and the returned logger
	// automatically carries `correlation_id` + trace context.
	//
	// nil is tolerated — RequestLogger becomes a no-op and handlers
	// fall back to slog.Default. Production wiring in api/cmd/main.go
	// SHOULD set this (Beta Logs Gate requirement).
	ContextLogger  *pkglogging.ContextLogger
	DB             healthhttp.DBHealthChecker
	HealthServices []healthhttp.ServiceHealthChecker
	// DeployDependencies holds the last check of the deploy path's dependencies: the deep
	// health shows it and the deploy, rollback and promote routes refuse while one is down
	// (#1016). Nil refuses nothing.
	DeployDependencies *healthhttp.DependencyMonitor
	TokenValidator     mwauth.TokenValidator
	MemberStore        mwauth.MembershipStore
	ProjectStore       ports.ProjectStore
	TenantCRMgr        ports.TenantCRManager
	// ProjectDeletions records the deletions DELETE /api/v1/projects/... asks for (#1011).
	ProjectDeletions projectshttp.DeletionScheduler
	// PlanTierStore wires the canonical tier resolver (subscriptions.plan
	// active row → PlanTier enum per ADR D4 of plan
	// 2026-06-15-code-review-49-findings-remediation). nil-safe — when
	// nil, ProjectHandler/ScaleHandler fall back to PlanTierStarter
	// silently (the historical behavior). QA Run-3 #123 closure
	// requires this to be wired so admin@getloopscale.com (team tier) is
	// served correctly.
	PlanTierStore pkgdomain.PlanTierStore
	// TenantCellResolver reads tenants.cell_id so the Tenant CR the project handler
	// creates names the tenant's placed cell (#412).
	TenantCellResolver projectshttp.TenantCellResolver
	// T4.1 of plan 2026-06-09-m2-operator-canonical-fix v1.4 (ADR D4):
	// optional EnvironmentEnsurer wired into the project Create handler
	// so every new project gets a `production` env auto-created. Reuses
	// the same EnvironmentEnsurer interface (and concrete
	// platform.EnvironmentEnsurer implementation) already wired by the
	// build handler — single source of truth for env creation / PG
	// environments row writes. nil-safe: when nil, ProjectHandler.Create
	// behaves identically to the pre-T4.1 handler (TestProjectCreate_BackwardCompatNoEnsurer).
	ProjectEnvEnsurer promotehttp.EnvironmentEnsurer
	// ObjectUploader and SourceArchives are both required for the source
	// upload route: an upload is stored as an archive the build downloads and
	// recorded under the id a deploy names.
	ObjectUploader sourceroutes.ObjectUploader
	SourceArchives sourcearchive.Registry
	SourceBucket   string // S3 bucket name for source archives (env: SOURCE_BUCKET)
	// EnvBlocklistMode is how a reserved services.json env key is handled on
	// upload (config.Config.EnvBlocklistMode, env LOOP_RUNTIME_ENV_BLOCKLIST_MODE).
	// The zero value enforces.
	EnvBlocklistMode source.EnvBlocklistMode
	EventStore       sse.EventStore
	BuildStoreReader sse.BuildStoreReader
	BootstrapStore   ports.BootstrapStore
	BootstrapSecret  string                        // SEC-003: shared secret for /internal/bootstrap auth
	CellPlacement    bootstrap.CellPlacementEngine // ADR-0008: Cell assignment for new tenants
	// EdgeRoute serves /internal/edge/route (host -> cell for the edge). Nil when no
	// edge token is configured or the route index could not be built.
	EdgeRoute http.Handler
	// PlanLimits serves /internal/v1/tenants/{tenantID}/plan-limits behind the workload
	// authenticator (workloadauth.Require). Nil when no service account may read it.
	PlanLimits http.Handler
	// PlatformEvents serves POST /internal/v1/events behind the workload authenticator. Nil
	// when no service account may post events.
	PlatformEvents http.Handler
	// TenantProvisioning serves POST /internal/v1/tenants behind the workload authenticator.
	// Nil leaves the route unregistered.
	TenantProvisioning http.Handler

	CellDiscovery  healthhttp.CellDiscoveryChecker // MEET-053 A-04: optional — nil for StaticRouter
	ShutdownCtx    context.Context
	ShutdownCancel context.CancelFunc
	BuildHandler   *buildshttp.BuildHandler
	// CHG-2026-04-25-ATTESTATION-WIRE Phase 6: handler for
	// GET /api/v1/builds/{id}/attestation. Wired in api/cmd/setup_routes.go
	// against PostgresAttestationStore.
	BuildAttestationHandler *buildshttp.BuildAttestationHandler
	// Sprint 6 / T1.2: handler for GET /api/v1/builds/{id}/sbom. Returns
	// per-app SBOM metadata + presigned download URLs from S3.
	BuildSBOMHandler    *buildshttp.BuildSBOMHandler
	ArgoCallbackHandler *argocdhttp.ArgoCallbackHandler
	LogsHandler         *logshttp.LogsHandler
	LogStreamHandler    *logshttp.LogStreamHandler
	RollbackHandler     *rollbackhttp.RollbackHandler
	PromoteHandler      *promotehttp.PromoteHandler
	// AppRemovalHandler removes an environment's last app (#1999).
	AppRemovalHandler *releasehttp.AppRemovalHandler
	// PauseHandler pauses and resumes an environment its cell's operator delivers.
	PauseHandler        *pausehttp.Handler
	StatusHandler       *statushttp.StatusHandler
	MetricsProxyHandler *projectmetricshttp.MetricsProxyHandler // T1.2 J-18 — Prometheus query_range proxy
	// DeployTimelineStore wires GET /api/v1/deploys/{deployID}/timeline
	// per plan deploy-timeline-canonical-5-phases T5.1. nil-safe: when
	// nil, the route is omitted (legacy / test paths). Production wires
	// aggregator.SSEEventSink-backed PostgresEventStore that satisfies
	// the DeployTimelineEventStore contract.
	DeployTimelineStore timelinehttp.DeployTimelineEventStore
	ScaleHandler        *scalinghttp.ScaleHandler
	BuildListHandler    *buildshttp.BuildListHandler
	// BuildStatsHandler serves GET /api/v1/builds/stats — the tenant-scoped
	// deploys aggregate for the Overview sparkline (J-06 D2). Nil disables the route.
	BuildStatsHandler  *buildshttp.BuildStatsHandler
	EnvironmentHandler *environmentshttp.EnvironmentHandler
	TeamHandler        *teamshttp.TeamHandler
	// AUDIT-10: narrow store for /whoami username lookup. Nil is legal (handler
	// omits username field). Implemented by store.PostgresTeamStore.
	AuthUserLookup authhttp.UsernameLookup
	// Plan T2.5 D8 full: persistent active-team selection. Nil is legal
	// (handler degrades to JWT middleware heuristic; /team/switch returns 501).
	ActiveTeamStore      authhttp.ActiveTeamStore
	DomainHandler        *domainshttp.DomainHandler
	GitHubWebhookHandler http.Handler
	// Artifacts serves shared artifacts. Nil leaves every artifact route
	// unregistered, recorded as the artifacts and artifact_content surfaces.
	Artifacts *ArtifactRoutes
	// Surfaces collects the router's registration decisions so a surface that
	// was skipped for a missing dependency can be SEEN — via
	// `loop_runtime_api_surface_enabled` — instead of only being discovered by whoever
	// hits the 404. Nil is legal and means "nobody is observing", which is what
	// a focused unit test wants; the production path wires it. B-104.
	Surfaces          *surfaces.Registry
	RepositoryHandler *repositorieshttp.RepositoryHandler
	// Plan J-09 T2.1 (2026-06-05): dashboard repo picker source.
	IntegrationsGitHubHandler *integrationshttp.IntegrationsGitHubHandler
	PreviewHandler            *previewhttp.PreviewHandler // Sprint 5 / T2.3 — preview environments
	IsProduction              bool
	// DeliveryPlane is LOOP_RUNTIME_DELIVERY_PLANE. Without one (none, #1912) every route that
	// needs a cell answers 409 NO_DELIVERY_PLANE (no_delivery_plane.go), and the health routes
	// report the mode. The zero value is an install with cells.
	DeliveryPlane       config.DeliveryPlane
	AuditWriter         mwaudit.AuditWriter
	AuditHandler        *audithttp.AuditHandler
	TenantDeletionStore tenantshttp.TenantDeletionStore
	// TenantDeletionGracePeriod is config.TenantDeletionGracePeriod (#874).
	TenantDeletionGracePeriod time.Duration
	// TenantDeletionScheduler records a team's deletion request against its Account's billing
	// on the cross-tenant pool; DELETE /api/v1/tenants/{id} schedules nothing without it (#2002).
	TenantDeletionScheduler ports.TenantDeletionScheduler
	// BillingHandler — T1.6 of deep-review-remediation-plan (closes
	// find_billing_route_not_wired HIGH). Wires GET /api/v1/billing and
	// POST /api/v1/billing/portal. Nil-safe: when nil, the routes are
	// skipped and CLI returns its own error rather than 404.
	BillingHandler    *billinghttp.BillingHandler
	CORSAllowedOrigin string // CORS_ALLOWED_ORIGIN — empty in production blocks all cross-origin requests
	// Timeouts are the HTTP server's timeouts.
	Timeouts HTTPTimeouts
	// SSE configures every live stream the router serves.
	SSE SSEConfig
	// Guards are the per-route protections the route chains are built from.
	Guards RouteGuards
	// Secrets carries what the secret routes and the secret broker need.
	Secrets SecretsConfig
	// Admin carries the collaborators of the operator (admin) routes.
	Admin AdminConfig
	// Auth is the authenticator every user route and admin route goes
	// through. Nil means an Authenticator with no secrets configured: user
	// routes still validate tokens, and admin routes refuse everyone.
	Auth *mwauth.Authenticator
	// Maintenance is LOOP_RUNTIME_MAINTENANCE_MODE, parsed at boot. The zero value is off.
	Maintenance policy.MaintenanceSetting
}

// HTTPTimeouts are the HTTP server's timeouts (configurable via env vars).
type HTTPTimeouts struct {
	ReadHeader time.Duration
	Read       time.Duration
	Idle       time.Duration
	// Shutdown bounds the graceful stop.
	Shutdown time.Duration
}

// SSEConfig configures the live streams (build, project, signals, logs,
// deploy timeline).
type SSEConfig struct {
	HeartbeatInterval    time.Duration
	PollInterval         time.Duration
	SafetyTimeout        time.Duration
	MaxConcurrentStreams int64
}

// RouteGuards are the protections the route chains are assembled from. Each
// is optional unless a route family says otherwise; a nil guard is skipped
// and, where it matters, recorded as a disabled surface.
type RouteGuards struct {
	// RateLimiter limits each signed-in identity: reads in front of every
	// protected route, mutations on the routes that declare it.
	RateLimiter *ratelimit.RateLimiter
	// IPRateLimit is the pre-auth per-IP limiter, mounted first so
	// brute-force attempts are dropped before authentication (T2.4).
	IPRateLimit *ratelimit.IPRateLimiter
	// VerifyRateLimiter limits POST /domains/{domain}/verify per
	// (tenant, domain) (J11D7: 1 re-verify per 30 seconds).
	VerifyRateLimiter *ratelimit.VerifyRateLimiter
	// IdempotencyStore backs the Idempotency-Key routes.
	IdempotencyStore policy.IdempotencyStore
	// PlanLimiter gates rate-style plan limits (builds/month, seats,
	// environments, concurrent deploys).
	PlanLimiter *enforcement.PlanLimiter
	// PlanUsage measures the usage PlanLimiter gates (builds this month,
	// permanent environments, seats). Set together with PlanLimiter; each
	// method is an enforcement.UsageCounter.
	PlanUsage PlanUsage
	// CostEnforcer gates quantity-style metrics (egress bytes, registry
	// pulls, build minutes) against per-plan caps. Nil passes through and
	// records the decision as `disabled`.
	CostEnforcer *policy.CostEnforcer
	// Standing answers the billing standing of a tenant's Account; the routes that build,
	// deploy or change what runs refuse a suspended Account with it. Set together with
	// PlanLimiter; nil passes through.
	Standing standing.Source
	// UpgradeURL is where a plan-limit refusal points the user.
	UpgradeURL string
	// PGPoolGate refuses mutations while the database pool is saturated
	// (hysteresis gate, B-054). Nil disables it.
	PGPoolGate policy.PoolGate
}

// SecretsConfig carries what the secret routes and the secret broker need.
type SecretsConfig struct {
	// Store persists secrets. Required for the secret routes.
	Store secretshttp.SecretStore
	// EnvLocker is the environment lock every secret mutation takes, so a
	// write serializes with a deploy capturing config. Required: without it
	// the secret routes are not mounted (a recorded disabled surface), never
	// mounted unlocked.
	EnvLocker secretshttp.SecretEnvLocker
	// K8sSync mirrors secrets to the runtime cluster. Optional.
	K8sSync secretshttp.SecretK8sSync
	// AuditLogger writes the SECRET_* audit rows. Nil only without a database.
	AuditLogger secretshttp.AuditLogger
	// ProjectChecker makes bulk writes answer an identical 404 for a
	// project of another tenant and a missing one (existence-leak
	// prevention). Nil skips the check.
	ProjectChecker secretshttp.SecretProjectChecker
	// FetchHandler serves /internal/v1/secret-fetch/{tenant_id}/{name}, the
	// broker the runtime cluster resolves secrets through. Nil leaves the
	// route unregistered (the caller retries on 404).
	FetchHandler http.HandlerFunc
}

// AdminConfig carries the collaborators of the operator (admin) routes; each
// route is mounted only when its collaborator is set.
type AdminConfig struct {
	// APIEnabled is the LOOP_RUNTIME_ADMIN_API feature flag: off, the admin routes
	// answer 404 even to an authorized operator.
	APIEnabled       bool
	Evictor          placementhttp.TenantEvictor
	Pinner           placementhttp.CellPinner
	ReleaseInspector release.ReleaseInspector
}

// Run starts the HTTP server with graceful shutdown.
func Run(cfg Config) error {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	// A-05: ShutdownCtx and ShutdownCancel are created in main.go and shared
	// with all background goroutines (reaper, cleaner, pruner, callbacks).
	// Run() calls ShutdownCancel on SIGTERM/SIGINT so goroutines stop before
	// the connection pool closes.
	if cfg.ShutdownCtx == nil || cfg.ShutdownCancel == nil {
		// Safety fallback — should not happen in production.
		ctx, cancel := context.WithCancel(context.Background())
		cfg.ShutdownCtx = ctx
		cfg.ShutdownCancel = cancel
	}

	// B-104: the router decides, per surface, whether to register it. Those
	// decisions used to vanish. A registry collects them, the gauge publishes
	// them, and the summary below names every surface that is off — so a missing
	// dependency is something operations can alert on rather than something a
	// customer discovers when their `git push` builds nothing.
	if cfg.Surfaces == nil {
		cfg.Surfaces = surfaces.NewRegistry()
	}

	router := NewRouter(cfg)

	appmetrics.PublishSurfaces(cfg.Surfaces.All())
	if off := cfg.Surfaces.Disabled(); len(off) > 0 && cfg.Logger != nil {
		for _, s := range off {
			cfg.Logger.Warn("http surface disabled — a dependency it needs is absent",
				"surface", s.Name, "reason", s.Reason)
		}
	}

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           router,
		ReadHeaderTimeout: cfg.Timeouts.ReadHeader,
		ReadTimeout:       cfg.Timeouts.Read,
		IdleTimeout:       cfg.Timeouts.Idle,
		// WriteTimeout intentionally omitted — SSE streams (/builds/{id}/stream)
		// are long-lived connections that must remain open for the duration of a
		// build (up to 30 minutes). Setting a server-wide WriteTimeout would kill
		// those connections prematurely.
	}

	// Start metrics server on a separate port (not publicly accessible)
	metricsSrv := NewMetricsServer(cfg.MetricsPort)
	go func() {
		cfg.Logger.Info("metrics server starting", "port", metricsSrv.Addr)
		if err := metricsSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			cfg.Logger.Error("metrics server failed", "error", err)
		}
	}()

	// Graceful shutdown
	shutdown := make(chan os.Signal, 1)
	signal.Notify(shutdown, syscall.SIGTERM, syscall.SIGINT)

	errCh := make(chan error, 1)
	go func() {
		cfg.Logger.Info("server starting", "port", cfg.Port)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case sig := <-shutdown:
		cfg.Logger.Info("shutdown signal received", "signal", sig.String())
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}

	// Step 1: Cancel the shared shutdown context. This signals ALL background
	// goroutines (reaper, cleaner, pruner, callback processors) to stop.
	cfg.ShutdownCancel()

	shutdownTimeout := cfg.Timeouts.Shutdown
	if shutdownTimeout == 0 {
		shutdownTimeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	cfg.Logger.Info("shutting down gracefully")

	// Step 2: Shut down HTTP servers (drain in-flight requests).
	if err := metricsSrv.Shutdown(ctx); err != nil {
		cfg.Logger.Error("metrics server shutdown failed", "error", err)
	}

	// Step 3: After Run() returns, main.go defers execute in LIFO order:
	//   a) bgWg wait (up to 30s for background goroutines to finish)
	//   b) dbAdapter.Close() (connection pool closed only after goroutines drain)
	return srv.Shutdown(ctx)
}

// PlanUsage is the usage port the plan-limit middlewares count through. A
// counting error is returned, never read as zero: the middleware fails closed.
type PlanUsage interface {
	BuildsThisMonth(ctx context.Context, tenantID string) (int, error)
	// EnvironmentsBeyondProduction counts one project's environments other than production,
	// the usage the per-project environment limit compares (#257).
	EnvironmentsBeyondProduction(ctx context.Context, tenantID, project string) (int, error)
	Seats(ctx context.Context, tenantID string) (int, error)
}

// unconfiguredPlanUsage stands in when a PlanLimiter is wired without a
// PlanUsage. Every count fails, so the middleware refuses the request rather
// than enforcing against a usage of zero. With no PlanLimiter the middleware
// passes through before counting, so dev boots are unaffected.
type unconfiguredPlanUsage struct{}

var errPlanUsageUnconfigured = errors.New("plan usage store is not configured")

func (unconfiguredPlanUsage) BuildsThisMonth(context.Context, string) (int, error) {
	return 0, errPlanUsageUnconfigured
}

func (unconfiguredPlanUsage) EnvironmentsBeyondProduction(context.Context, string, string) (int, error) {
	return 0, errPlanUsageUnconfigured
}

func (unconfiguredPlanUsage) Seats(context.Context, string) (int, error) {
	return 0, errPlanUsageUnconfigured
}

// planUsage returns the configured PlanUsage, or one that refuses to count.
func (g *RouteGuards) planUsage() PlanUsage {
	if g.PlanUsage == nil {
		return unconfiguredPlanUsage{}
	}
	return g.PlanUsage
}

// ArtifactRoutes are the handlers of shared artifacts and the usage the
// "artifacts" plan limit counts.
type ArtifactRoutes struct {
	Handler *artifactshttp.Handler
	Content *artifactshttp.ContentHandler
	// Count is the tenant's number of artifacts, for the plan limit.
	Count enforcement.UsageCounter
}
