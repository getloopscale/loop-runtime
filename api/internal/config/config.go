// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package config centralizes all environment-based configuration for the LoopRuntime API.
// Every value has a sensible default for local k3d development (LOOP_RUNTIME_ENV=development,
// which must be set explicitly).
// In production (LOOP_RUNTIME_ENV=production), security-sensitive values MUST be set explicitly.
package config

import (
	"errors"
	"fmt"
	"github.com/getloopscale/loop-runtime/api/internal/buildlimits"
	"github.com/getloopscale/loop-runtime/pkg/naming"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/billing/standing"
	"github.com/getloopscale/loop-runtime/pkg/gitearepo"
)

// T1.3 (plan 2026-05-21-deep-review-remediation): dev-default sentinels are
// declared as constants so both users of each literal — the fallback in Load()
// and the production guard in validateProductionCredentials — read the same
// value. A literal repeated in the two places is a literal that can diverge, and
// the half that diverges is the guard: it would stop recognising the default it
// exists to refuse.
//
// These ARE credential values, not names, so gosec G101 is not a false positive.
// What makes them safe is not their content: it is that
// validateProductionCredentials REFUSES TO START when LOOP_RUNTIME_ENV is production and
// any of them survived. Dev is the only environment where they are reachable.
//
// (A previous version of this comment also claimed a "no-hardcoded-credentials
// gate exempts this file by name". No such gate exists — grep over
// cmd/loop-runtime-ops/internal/quality/ finds neither this path nor `devDefault`. The
// claim was removed rather than left to be trusted.)
const (
	devDefaultMinIOAccessKey = "loop-runtime-admin"
	//nolint:gosec // G101: dev default, refused in production by validateProductionCredentials
	devDefaultMinIOSecretKey = "loop-runtime-dev-password"
	//nolint:gosec // G101: dev default, refused outside development by validateArgoCallbackSecret
	devDefaultArgoCallbackSecret = "loop-runtime-dev-callback-secret"
	//nolint:gosec // G101: dev default, refused in production by validateProductionCredentials
	devDefaultBootstrapSecret = "loop-runtime-dev-bootstrap-secret"
)

// Config holds all API server configuration, read from environment variables at startup.
type Config struct {
	// loadErrors are the variables Load could not parse; Validate reports them.
	loadErrors []error
	// loaded is set by Load: the configuration of a process starting from its environment,
	// where Validate also refuses what no process may start with (validateProgressiveDelivery).
	loaded bool

	// Server
	Port        string
	MetricsPort string
	Env         string // "development" or "production"

	// TracingEnabled turns OpenTelemetry export on (LOOP_RUNTIME_TRACING_ENABLED,
	// default true); OTelEndpoint is the collector (OTEL_EXPORTER_OTLP_ENDPOINT,
	// empty = the tracing package default).
	TracingEnabled bool
	OTelEndpoint   string

	// GitHubAPIBaseURL is the GitHub REST root (GITHUB_API_BASE_URL); a GitHub
	// Enterprise Server install points it at its appliance.
	GitHubAPIBaseURL string

	// GitHubWebBaseURL is the GitHub web root (GITHUB_WEB_BASE_URL), where the
	// App's user authorization exchanges its code. A GitHub Enterprise Server
	// install points it at its appliance.
	GitHubWebBaseURL string

	// GitHubWebhookWorkers is how many GitHub webhook deliveries one API pod
	// processes at once (GITHUB_WEBHOOK_WORKERS, default 2, #879). Each holds
	// up to one database connection while it runs, so it stays below
	// DB_MAX_CONNS. A push packs its source on the worker: 4.2 s of CPU for
	// 20 MB, 14.2 s for 100 MB, so two fit the API's 500m limit. More workers
	// need more CPU with them.
	GitHubWebhookWorkers int

	// CosignImage and SyftImage override the build's signer and SBOM scanner
	// images (LOOP_RUNTIME_COSIGN_IMAGE / LOOP_RUNTIME_SYFT_IMAGE); empty = built-in images.
	CosignImage string
	// BuildWorkspaceStorageClass is the StorageClass of the build workspace PVC
	// (LOOP_RUNTIME_BUILD_WORKSPACE_STORAGE_CLASS); empty = the build cluster's default.
	BuildWorkspaceStorageClass string
	SyftImage                  string

	// EnvBlocklistMode is how services.json env keys on the reserved blocklist
	// are handled (LOOP_RUNTIME_ENV_BLOCKLIST_MODE): "enforce" (default) or "warn".
	// Warn is refused in production.
	EnvBlocklistMode string

	// HTTP Server Timeouts
	ReadHeaderTimeout    time.Duration
	ReadTimeout          time.Duration
	IdleTimeout          time.Duration
	GracefulShutdownTime time.Duration

	// Database
	DatabaseURL string // DATABASE_URL — validated for sslmode in production

	// WorkerDatabaseURL — T3.1 of plan 2026-06-01-p3-infra-observability-
	// test-debt v1.1 ADR D3. Connection string for background loops
	// (reconcile, convergence, reapers, idempotency cleaner). When set,
	// background loops use this URL with the `loop_runtime_worker` non-owner
	// role so RLS policies apply (the `loop-runtime` owner bypasses RLS by
	// design — see migration 000023 header). When EMPTY, background
	// loops fall back to DatabaseURL (legacy behavior; RLS bypass via
	// owner — works but loses defense-in-depth). Validation requires
	// the URL to be non-empty in IsProduction() once migration 000023
	// has shipped (operator-controlled rollout via env var).
	WorkerDatabaseURL string // LOOP_RUNTIME_WORKER_DATABASE_URL
	// Database Pool
	DBMaxConns         int32
	DBMinConns         int32
	DBMaxConnIdleTime  time.Duration
	DBMaxConnLifetime  time.Duration
	DBHealthCheckTime  time.Duration
	DBConnectTimeout   time.Duration
	DBStatementTimeout string // milliseconds as string for PostgreSQL runtime param

	// HTTP Clients
	HTTPClientTimeout   time.Duration
	ArgocdClientTimeout time.Duration

	// Kubernetes Contexts
	MgmtKubeconfig     string
	MgmtKubeContext    string
	BuildKubeconfig    string
	BuildKubeContext   string
	RuntimeKubeconfig  string
	RuntimeKubeContext string

	// Service URLs
	GiteaURL             string
	GiteaCrossClusterURL string
	// B77 (end-to-end-deploy-validation-plan iter 11) — Gitea organization
	// where tenant gitops repos live. Default "loop-runtime" preserves prior behavior;
	// configurable via GITEA_ORG env var.
	GiteaOrg                  string
	APICrossClusterURL        string
	ArgocdURL                 string
	MinIOEndpoint             string
	MinIOCrossClusterEndpoint string // Used by build cluster workflows to reach MinIO
	SourceBucket              string // S3 bucket for source bundles (default: "loop-runtime-builds")
	// StaticAssetsBucket holds the build SBOMs and the files of shared artifacts
	// (STATIC_ASSETS_BUCKET, named for the static app delivery that was
	// removed); empty selects the build pipeline's default,
	// loop-runtime-static-assets, and leaves shared artifacts off.
	StaticAssetsBucket string
	RegistryURL        string
	RegistryInsecure   bool // true for local dev registries without TLS

	// Cosign keyless signing config (M2 T8.0 of plan 2026-05-27-M07-to-3-85 — v1.1 EC-3 wire env var).
	// CosignKeyless=false (default): keyed mode via cosign-signing-key Secret.
	// CosignKeyless=true: keyless via Fulcio + Rekor + projected SA token.
	// Requires Sigstore stack provisioned on build cluster (per plan M2 Phase 7).
	// Without this wire, the helm values become pod env but InfraParams stays at its
	// default false (keyed) — the silent "Implemented but not wired" pattern from CLAUDE.md.
	CosignKeyless       bool
	CosignAttestEnabled bool   // SLSA L3 SBOM-to-image attestation; requires CosignKeyless=true
	CosignFulcioURL     string // Override default Fulcio URL when CosignKeyless=true. Empty = cosign default (sigstore public).
	CosignRekorURL      string // Override default Rekor URL when CosignKeyless=true. Empty = cosign default.

	// T1.2 of plan 2026-05-28-meet-001-engineering-closure v1.1.
	// CR-1 fix from MEET-2026-05-28-001: `--insecure-skip-verify` was hardcoded
	// unconditionally in cosign sign + attest scripts. Single env var flip
	// (LOOP_RUNTIME_COSIGN_KEYLESS=true) bypassed SCT verification globally.
	//
	// CosignInsecureSkipSCT: render `--insecure-skip-verify` flag in cosign
	// sign/attest commands. ONLY for LOCAL k3d with self-hosted CTLog whose
	// public key isn't in the default TUF root. Default false.
	//
	// CosignTUFRootPinned: TUF root has been pinned (operator ceremony complete +
	// Pulumi sigstore.ts deployed with `tufPreMintedKeys`). Default false.
	//
	// Validate() rejects CosignInsecureSkipSCT=true && IsProduction() &&
	// !CosignTUFRootPinned (the "skip SCT in prod without TUF" attack vector).
	CosignInsecureSkipSCT bool
	CosignTUFRootPinned   bool

	WorkloadIngressURL string
	BaseDomain         string // Base domain for app hostnames (e.g., "loop-runtime.local", "loop-runtime.cloud")
	// PreviewPublicDomain is the wildcard domain used to compose public
	// preview URLs surfaced to users. When empty, falls back to BaseDomain
	// (legacy behavior). Set to the Caddy/CF wildcard root in environments
	// where previews are exposed via an edge proxy distinct from the
	// internal IngressRoute SNI domain (e.g., dev-public:
	// `preview-dev.getloopscale.app` while BaseDomain stays `loop-runtime.local`).
	//
	// URL convention: <tenant>-<project>-<entryApp>-preview-pr-N.<PreviewPublicDomain>
	// where <entryApp> is the first server/frontend app in loopzero.yaml — this
	// matches the IngressRoute Host emitted by appHostname() so the Caddy
	// wildcard block reverse-proxies cleanly to Traefik.
	PreviewPublicDomain string
	// PublicDomain is the wildcard domain used to compose public app URLs
	// surfaced to users for PERMANENT environments (production, staging,
	// etc. — non-preview). When empty, status.url emit is suppressed and
	// the dashboard renders "URL pending" badge (per ADR D3 of plan
	// 2026-06-12-dashboard-journey-j25-live-url-discoverability).
	// Set to the Caddy/CF wildcard root in environments where apps are
	// exposed via an edge proxy distinct from the internal IngressRoute
	// SNI domain (e.g., dev-public: `prod-dev.getloopscale.app` while
	// BaseDomain stays `loop-runtime.local`).
	//
	// URL convention: <tenant>-<project>-<entryApp>-<env>.<PublicDomain>
	// where <entryApp> is the first server/frontend app in loopzero.yaml — this
	// matches the IngressRoute Host emitted by appHostname() (single source
	// of truth: pkg/naming.AppHostname) so the Caddy wildcard block
	// reverse-proxies cleanly to Traefik. Mirror of PreviewPublicDomain
	// for permanent envs (FAANG canonical J-25 sponsor walkthrough catch
	// 2026-06-12 — closes catches #21+#22).
	PublicDomain string
	// ArtifactsHost is the host shared artifacts are served from, such as
	// artifacts.staging.getloopscale.app (LOOP_RUNTIME_ARTIFACTS_HOST). It must be
	// a host of its own, under the tenant content zone, so an artifact never runs
	// on the console's or the API's origin. Empty leaves the artifact routes
	// unregistered.
	ArtifactsHost string
	// ArtifactsFrameAncestors are the origins allowed to frame an artifact
	// (LOOP_RUNTIME_ARTIFACTS_FRAME_ANCESTORS): the console. Defaults to
	// CORS_ALLOWED_ORIGIN.
	ArtifactsFrameAncestors string
	// GrafanaBaseURL is the deep-link root for Grafana dashboards surfaced from
	// the J-18 Status / Runtime Health page. Templated by StatusHandler into
	// statusResponse.MetricsRangeURL as
	// `<GrafanaBaseURL>/d/loop-runtime-project?var-project=<name>&var-env=<env>`.
	// Empty disables the affordance — dashboard renders "Open in Grafana" as
	// disabled (honest, per ADR D2 of plan 2026-06-06-dashboard-journey-j18-
	// status-runtime-health v1.1).
	// Set via LOOP_RUNTIME_GRAFANA_BASE_URL env var.
	GrafanaBaseURL string
	// B14 (MEET-2026-04-23-058): cert-manager ClusterIssuer used for all app TLS
	// Certificates. REQUIRED per-environment (prod: letsencrypt-prod; dev: loop-runtime-ca-issuer).
	// Set via LOOP_RUNTIME_CLUSTER_ISSUER env var. Empty = Validate() fatal at startup.
	ClusterIssuer string
	// CustomDomainTLS is LOOP_RUNTIME_CUSTOM_DOMAIN_TLS: where TLS for a custom domain ends.
	// "edge" where loop-edge serves custom domains, "cell" where the cell's Traefik does
	// with a cert-manager Certificate per domain. Required: every API renders custom
	// domains. Read through CustomDomainTLSAtEdge (#991).
	CustomDomainTLS string

	// argo-rollouts-progressive-delivery-plan T1.2 (D6) — Prometheus URL for
	// canary AnalysisTemplate queries. Must be reachable from workload
	// cluster pods. For k3d local dev: "http://172.18.0.X:30090" (mgmt
	// NodePort). For prod: "http://prometheus.monitoring.svc.cluster.local:9090"
	// when prometheus is in the workload cluster, OR a reachable URL via
	// CF Tunnel/service mesh. Empty disables Prometheus-driven analysis
	// (canary still runs setWeight+pause but skips analysis steps).
	PrometheusAddress string

	// ProgressiveDelivery selects Rollout (canary) manifests over the legacy
	// Deployment (argo-rollouts-progressive-delivery D8). On by default; set
	// LOOP_RUNTIME_PROGRESSIVE_DELIVERY to "false" or "0" selects the legacy
	// Deployment during an incident rollback.
	ProgressiveDelivery bool

	// LeanResources halves the renderer's fallback resource defaults (T-08
	// contingency: fit 100 apps in the DO dev runtime cluster). Off by
	// default; LOOP_RUNTIME_LEAN_RESOURCES "true" or "1" turns it on.
	LeanResources bool

	// CanaryPausePercent scales every pause of the canary steps the renderer writes
	// (manifests.RenderInput.CanaryPausePercent): 100 renders the plan's pauses as they are,
	// 10 renders a 30s pause as 3s. The steps and their weights do not change. Production
	// keeps 100; an environment that redeploys all day to check the platform, such as
	// staging, sets less (LOOP_RUNTIME_CANARY_PAUSE_PERCENT, from 1 to 100, default 100).
	CanaryPausePercent int

	// Data-plane readiness poller (environments.ReadinessPoller,
	// loop-console#128): records per-environment ready replicas for the
	// dashboard badge. Off unless LOOP_RUNTIME_DATA_PLANE_POLLER_ENABLED; when on,
	// DataPlanePollerPrometheusURL is the Prometheus the api queries — the
	// one holding kube-state-metrics for the cells, reachable from the api
	// pod (unlike PrometheusAddress, which workload pods must reach).
	DataPlanePollerEnabled       bool
	DataPlanePollerPrometheusURL string
	DataPlanePollerInterval      time.Duration

	// Credentials (read from env vars or K8s secrets)
	GiteaToken     string
	ArgocdToken    string
	MinIOAccessKey string
	MinIOSecretKey string
	// ObjectStoreAWSCredentials is true when the pod has an IRSA role and no
	// static object store key: the store signs with the AWS credential chain.
	ObjectStoreAWSCredentials bool
	ArgoCallbackSecret        string
	BootstrapSecret           string // SEC-003: shared secret for POST /internal/bootstrap
	SecretEncryptionKey       string // SEC-001: 32-byte hex-encoded AES-256 key for secret encryption at rest

	// T2.5 of plan 2026-06-10-j22-openbao-transit-eso-sync v1.2 —
	// OpenBao transit encryption credentials. When OpenBaoTransitEnabled is
	// true, ALL secret writes are encrypted via OpenBao transit BEFORE
	// reaching PG (the SecretEncryptionKey AES path is ignored; an EC-05
	// boot log records `crypto_mode=transit aes_key_ignored=true`).
	OpenBaoTransitEnabled bool   // OPENBAO_TRANSIT_ENABLED — opt-in
	OpenBaoVaultAddr      string // OPENBAO_VAULT_ADDR (e.g. https://openbao.secrets-system.svc:8200)
	OpenBaoVaultRoleID    string // OPENBAO_VAULT_ROLE_ID — AppRole role_id
	OpenBaoVaultSecretID  string // OPENBAO_VAULT_SECRET_ID — AppRole secret_id
	OpenBaoSPKIPinSHA256  string // OPENBAO_SPKI_PIN_SHA256 — hex-encoded SHA-256 of leaf cert SPKI (optional)

	// Argo Workflows
	ArgoNamespace string

	// Circuit Breaker
	CBKey            string
	CBOpenThreshold  int
	CBCloseThreshold int
	CBRetryInterval  time.Duration

	// ArgoCD Sync
	ArgocdPollInterval time.Duration
	ArgocdSyncTimeout  time.Duration
	ArgocdInsecure     bool

	// SSE
	SSEHeartbeatInterval    time.Duration
	SSEPollInterval         time.Duration
	SSESafetyTimeout        time.Duration
	SSEMaxConcurrentStreams int

	// Auth
	AuthCacheTTL time.Duration

	// Source Upload
	MaxBundleSize      int64
	MultipartMaxMemory int64

	// Build Reaper
	BuildQueueTimeout     time.Duration
	BuildRunningTimeout   time.Duration
	BuildReleasingTimeout time.Duration
	BuildCancelTimeout    time.Duration
	BuildReaperInterval   time.Duration

	// Release Reaper (spec §5.2)
	ReleaseReadyTimeout   time.Duration
	ReleasePendingTimeout time.Duration
	ReleaseReaperInterval time.Duration

	// Build Reconcile Loop (C-01 fix)
	ReconcileInterval time.Duration

	// Loki (build log aggregation)
	LokiURL string

	// Cloudflare (edge route KV + Zone Management)
	CFAPIToken       string // Cloudflare API token
	CFAccountID      string // Cloudflare account ID
	CFKVNamespaceID  string // KV namespace ID for routing table
	CFZoneManagement bool   // Enable CF Zone Management for custom domains (v2)

	// CORS
	CORSAllowedOrigin string // CORS_ALLOWED_ORIGIN — required in production, open in dev

	// JWT Authentication (Sprint 11 — Ory Hydra integration).
	// JWKS endpoint for validating tokens issued by the platform sign-up flow
	// (https://app.<domain> account registration). Earlier prototypes
	// referenced GitHub PAT validation; that path was removed — platform
	// tokens are the only accepted credential for `loopscale login --token`.
	// Env: JWKS_ENDPOINT (e.g., "http://ory-hydra-public.ory.svc.cluster.local:4444/.well-known/jwks.json")
	JWKSEndpoint string
	// JWTIssuer is the expected issuer in JWT tokens (must match Hydra config).
	// Env: JWT_ISSUER (e.g., "http://ory-hydra-public.ory.svc.cluster.local:4444/")
	JWTIssuer string

	// Roadmap 02 — API Loop Extraction feature flag.
	//
	// When DisableLegacyLoops is true, the API process skips leader election
	// and does NOT start ANY of the background loops (build reconcile, build
	// reaper, release reaper, release convergence, idempotency cleaner, SSE
	// event pruner, domain provisioner, domain health checker, cell metrics).
	// The API continues to serve HTTP requests; the controller binary
	// (cmd/controller/) is expected to run the loops instead.
	//
	// Default: false (loops run in the API, matching pre-extraction behavior).
	// When the controller binary is fully rolled out, this flag defaults to
	// true on the API Deployment and the controller Deployment runs the loops.
	// Setting it back to false is the documented rollback path.
	//
	// Env: LOOP_RUNTIME_DISABLE_LEGACY_LOOPS ("true" to disable loops in the API).
	DisableLegacyLoops bool

	// API process switches, read here once rather than ad hoc in main.
	//
	// PprofEnabled starts the pprof server (LOOP_RUNTIME_PPROF_ENABLED "true" or "1";
	// default off, dev/debug only) on PprofAddr (LOOP_RUNTIME_PPROF_ADDR, default
	// ":6060"), reachable by port-forward and never by the public ingress.
	PprofEnabled bool
	PprofAddr    string
	// CellGateway serves the cells' delivery agents over mutual TLS
	// (LOOP_RUNTIME_CELL_GATEWAY_*); an empty Addr leaves it off.
	CellGateway CellGatewayConfig
	// EnvReadinessChecker makes EnsureEnvironment poll the Environment CR
	// until status.phase is Active (LOOP_RUNTIME_ENV_READINESS_CHECKER "true").
	EnvReadinessChecker bool
	// BrokerToken is the bearer the ESO secret-fetch broker requires
	// (LOOP_RUNTIME_BROKER_TOKEN); empty disables the broker endpoint.
	BrokerToken string
	// BrokerTokens is LOOP_RUNTIME_BROKER_TOKENS: the broker's bearer per cell, as comma-separated
	// cell=token pairs. Read through BrokerCellTokens (#456).
	BrokerTokens string
	// EdgeRouteToken is the bearer the edge presents to /internal/edge/route
	// (LOOP_RUNTIME_EDGE_ROUTE_TOKEN); empty disables the route.
	EdgeRouteToken string
	// PlanLimitsReaders is LOOP_RUNTIME_PLAN_LIMITS_READERS: the service accounts, as
	// system:serviceaccount:<namespace>:<name> separated by commas, that may read a tenant's
	// plan and limits from /internal/v1/tenants/{tenantID}/plan-limits. Empty disables the
	// route.
	PlanLimitsReaders []string
	// TenantProvisioners is LOOP_RUNTIME_TENANT_PROVISIONERS: the service accounts, as
	// system:serviceaccount:<namespace>:<name> separated by commas, that may create a tenant
	// at /internal/v1/tenants (loop-console, at signup and team creation). Empty disables
	// the route.
	TenantProvisioners []string
	// PlatformEventSourcesJSON is LOOP_RUNTIME_PLATFORM_EVENT_SOURCES, read and checked by
	// PlatformEventSources: who may post which events to /internal/v1/events.
	PlatformEventSourcesJSON string
	// EdgeKVSARN is the CloudFront KeyValueStore the edge's CloudFront Function reads
	// the host to cell routes from (LOOP_RUNTIME_EDGE_KVS_ARN); empty publishes none there.
	EdgeKVSARN string
	// EdgeCanaryCells is LOOP_RUNTIME_EDGE_CANARY_CELLS: the cells that run an edge canary,
	// separated by commas. Read through EdgeCanaryCellIDs (#557).
	EdgeCanaryCells string
	// TenantRegistryECR says the tenant registry is ECR (LOOP_RUNTIME_TENANT_REGISTRY_ECR=true).
	// A build then asks it whether an image an earlier build signed still exists before
	// reusing it (#73), and every image a build pushes is held to the size cap of the
	// tenant's plan, an image over it deleted (#681). The API's role needs
	// ecr:DescribeImages, ecr:BatchGetImage and ecr:BatchDeleteImage on the tenant
	// repositories.
	TenantRegistryECR bool
	// TenantRegistryRoleARN is the tenant-registry role (LOOP_RUNTIME_TENANT_REGISTRY_ROLE_ARN)
	// the API assumes with the session tag loopscale:tenant=<tenant> for every call on a
	// tenant's repositories and for each build's push credential. Required with an ECR
	// tenant registry.
	TenantRegistryRoleARN string
	// TenantRegistrySessionSeconds is how long such a session lasts
	// (LOOP_RUNTIME_TENANT_REGISTRY_SESSION_SECONDS, 3600 by default, at most the role's
	// maximum session duration). It must outlast a build's deadline plus the credential margin.
	TenantRegistrySessionSeconds int
	// TenantRegistryKMSKeyARN encrypts the tenant repositories the API creates
	// (LOOP_RUNTIME_TENANT_REGISTRY_KMS_KEY_ARN); empty is AES256.
	TenantRegistryKMSKeyARN string
	// TenantRegistryUntaggedExpireDays and TenantRegistryKeepTaggedCount are the lifecycle
	// the API puts on every tenant repository it creates
	// (LOOP_RUNTIME_TENANT_REGISTRY_UNTAGGED_EXPIRE_DAYS, 7 by default, and
	// LOOP_RUNTIME_TENANT_REGISTRY_KEEP_TAGGED_COUNT, 10 by default).
	TenantRegistryUntaggedExpireDays int
	TenantRegistryKeepTaggedCount    int
	// BuildRegistryConfig is the BuildKit registry config every build gets when the tenant
	// registry is not ECR (LOOP_RUNTIME_BUILD_REGISTRY_CONFIG), such as {"auths":{}} for the
	// k3d development registry. It is a credential, so the chart sets it from a Secret. The
	// API refuses to start without one in that case.
	BuildRegistryConfig string
	// RegistrySweepDryRun keeps the sweep for repositories of deleted projects to reporting
	// what it would delete (#1018): LOOP_RUNTIME_REGISTRY_SWEEP_DRY_RUN, on unless "false".
	// A project's deletion and a team's purge delete their repositories either way.
	RegistrySweepDryRun bool

	// TenantDeletionGracePeriod is LOOP_RUNTIME_TENANT_DELETION_GRACE_PERIOD: how long a team
	// owner can restore a team they asked to delete before the tenant deletion worker
	// deletes it (#874). 24h by default; staging shortens it so its journey runs the
	// customer's path. It must be positive.
	TenantDeletionGracePeriod time.Duration
	// TrustedProxyCIDRs lists the proxies whose X-Forwarded-For the pre-auth
	// IP rate limit honours (LOOP_RUNTIME_TRUSTED_PROXY_CIDRS, comma-separated).
	TrustedProxyCIDRs string
	// BillingUpgradeURL is the upgrade link a quota refusal points to
	// (BILLING_UPGRADE_URL).
	BillingUpgradeURL string
	// BillingStanding is the policy every reader of an Account's plan and standing uses. Its
	// grace period is how long an Account whose renewal failed keeps running before it is
	// suspended, counted from when the subscription became past_due or unpaid
	// (LOOP_RUNTIME_BILLING_GRACE_PERIOD, #1388). The default, 14 days, covers Stripe's
	// Smart Retries, which retry a failed payment for up to 2 weeks by default
	// (https://docs.stripe.com/billing/revenue-recovery/smart-retries). A grace period that
	// is not positive is a load error, so Validate refuses to start.
	BillingStanding standing.Policy

	// Roadmap 07 — Backpressure and Admission Control.
	//
	// When AdmissionControl is true, the API consults the build admission
	// gate and pg-pool circuit breaker. At capacity returns HTTP 429 or 503.
	// Default: false — preserves pre-roadmap-07 behavior.
	// Env: LOOP_RUNTIME_ADMISSION_CONTROL
	AdmissionControl bool

	// MaxConcurrentBuildsPerCell: cell-level concurrent build limit.
	// Env: MAX_CONCURRENT_BUILDS_PER_CELL (default: 20)
	MaxConcurrentBuildsPerCell int

	// MaxTenantsPerCell: maximum tenants per cell for placement engine.
	// Env: MAX_TENANTS_PER_CELL (default: 5000)
	MaxTenantsPerCell int

	// MaxConcurrentBuildsPerTenant is THE per-tenant concurrent build limit:
	// the reconcile loop's backpressure, the admission gate's cap and the
	// Tenant CR's maxBuildConcurrency all read it (principle_violations#49).
	// Env: MAX_CONCURRENT_BUILDS_PER_TENANT (default: 3, the value the
	// reconcile loop enforced in production before the three copies were
	// merged). MAX_BUILDS_PER_TENANT, the loop's former copy, is accepted
	// when it agrees and refused at boot when it does not.
	MaxConcurrentBuildsPerTenant int

	// PGCircuitBreakerThresholdPct: pool utilization % above which mutations are rejected.
	// Env: PG_CIRCUIT_BREAKER_THRESHOLD_PCT (default: 90)
	PGCircuitBreakerThresholdPct int

	// UsePGClaims enables PG-backed processing claims for the reconcile
	// and convergence loops (Phase 0.2, scale-50k-plan). When true, both
	// loops use ClaimStore.Claim/Release in addition to sync.Map for
	// cross-replica dedup visibility.
	// Env: LOOP_RUNTIME_USE_PG_CLAIMS
	UsePGClaims bool

	// CHG-2026-04-30-DELETE-SINGLE-CELL: removed cfg.DynamicRouter and
	// cfg.SingleCell. Multi-cell is the only architecture. DynamicRouter
	// is used unconditionally; single-cell is the degenerate case of N=1
	// ClusterCredentials discovered. See setup_background.go:setupCellRouter.

	// ServiceAuthSecretCreatedAt is the ISO 8601 timestamp of when the
	// current service auth secret was created. Used to compute the age
	// metric (loop_runtime_service_auth_secret_age_seconds). If unset, the
	// process start time is used as a fallback (less accurate but still
	// triggers rotation alerts on long-running processes).
	// Env: LOOP_RUNTIME_SERVICE_AUTH_SECRET_CREATED_AT
	ServiceAuthSecretCreatedAt time.Time

	// KEDAEnabled is a feature gate for KEDA-based scale-to-zero support.
	//
	// When false (default), the API rejects autoscaling requests with
	// min:0 replicas — scale-to-zero is not supported without KEDA.
	// When true, the API allows min:0 and expects KEDA ScaledObjects
	// to manage the zero-to-one scaling transition.
	//
	// Env: LOOP_RUNTIME_KEDA_ENABLED
	KEDAEnabled bool

	// DeliveryPlane is whether the install builds and delivers apps (delivery_plane.go).
	//
	// Env: LOOP_RUNTIME_DELIVERY_PLANE
	DeliveryPlane DeliveryPlane
}

// Load reads all configuration from environment variables with sensible defaults.
func Load() Config {
	home, _ := os.UserHomeDir()
	defaultKubeconfig := home + "/.kube/config"

	l := &envLoader{}
	// An IRSA role means AWS S3 is the object store unless one is configured:
	// no in-cluster MinIO default endpoint and no dev default key.
	awsRole := hasAWSWebIdentity()
	cfg := Config{
		// Server
		Port:        envOr("PORT", "3001"),
		MetricsPort: envOr("METRICS_PORT", "9090"),
		// No default: a process that names no mode is not local development, and
		// validateEnv refuses to start it.
		Env: os.Getenv("LOOP_RUNTIME_ENV"),

		TracingEnabled:             envBool("LOOP_RUNTIME_TRACING_ENABLED", true),
		OTelEndpoint:               os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"),
		GitHubAPIBaseURL:           envOr("GITHUB_API_BASE_URL", "https://api.github.com"),
		GitHubWebBaseURL:           envOr("GITHUB_WEB_BASE_URL", "https://github.com"),
		GitHubWebhookWorkers:       l.int("GITHUB_WEBHOOK_WORKERS", 2),
		CosignImage:                os.Getenv("LOOP_RUNTIME_COSIGN_IMAGE"),
		BuildWorkspaceStorageClass: os.Getenv("LOOP_RUNTIME_BUILD_WORKSPACE_STORAGE_CLASS"),
		SyftImage:                  os.Getenv("LOOP_RUNTIME_SYFT_IMAGE"),
		EnvBlocklistMode:           strings.ToLower(strings.TrimSpace(envOr("LOOP_RUNTIME_ENV_BLOCKLIST_MODE", "enforce"))),

		// HTTP Server Timeouts
		ReadHeaderTimeout:    l.duration("SERVER_READ_HEADER_TIMEOUT", 10*time.Second),
		ReadTimeout:          l.duration("SERVER_READ_TIMEOUT", 30*time.Second),
		IdleTimeout:          l.duration("SERVER_IDLE_TIMEOUT", 120*time.Second),
		GracefulShutdownTime: l.duration("SERVER_GRACEFUL_SHUTDOWN", 15*time.Second),

		// Database
		DatabaseURL:       os.Getenv("DATABASE_URL"),
		WorkerDatabaseURL: os.Getenv("LOOP_RUNTIME_WORKER_DATABASE_URL"),
		// Database Pool
		DBMaxConns:         int32(l.int("DB_MAX_CONNS", 25)),
		DBMinConns:         int32(l.int("DB_MIN_CONNS", 5)),
		DBMaxConnIdleTime:  l.duration("DB_MAX_CONN_IDLE_TIME", 30*time.Second),
		DBMaxConnLifetime:  l.duration("DB_MAX_CONN_LIFETIME", 1*time.Hour),
		DBHealthCheckTime:  l.duration("DB_HEALTH_CHECK_PERIOD", 30*time.Second),
		DBConnectTimeout:   l.duration("DB_CONNECT_TIMEOUT", 5*time.Second),
		DBStatementTimeout: envOr("DB_STATEMENT_TIMEOUT", "30000"),

		// HTTP Clients
		HTTPClientTimeout:   l.duration("HTTP_CLIENT_TIMEOUT", 10*time.Second),
		ArgocdClientTimeout: l.duration("ARGOCD_CLIENT_TIMEOUT", 90*time.Second), // T1.1 D1: bumped 30→90s for concurrent Ginkgo load headroom

		// Kubernetes Contexts
		MgmtKubeconfig:     envOr("CORE_KUBECONFIG", defaultKubeconfig),
		MgmtKubeContext:    envOr("CORE_KUBE_CONTEXT", "k3d-loop-runtime-core"),
		BuildKubeconfig:    envOr("BUILD_KUBECONFIG", defaultKubeconfig),
		BuildKubeContext:   envOr("BUILD_KUBE_CONTEXT", "k3d-loop-runtime-build"),
		RuntimeKubeconfig:  envOr("CELL_0_KUBECONFIG", defaultKubeconfig),
		RuntimeKubeContext: envOr("CELL_0_KUBE_CONTEXT", "k3d-loop-runtime-cell-0"),

		// Service URLs
		GiteaURL:             envOr("GITEA_URL", gitearepo.DefaultInternalURL),
		GiteaCrossClusterURL: envOr("GITEA_CROSS_CLUSTER_URL", ""),
		GiteaOrg:             envOr("GITEA_ORG", "loop-runtime"),
		APICrossClusterURL:   envOr("API_CROSS_CLUSTER_URL", "http://loop-runtime-api.loop-runtime-system.svc.cluster.local:3001"),
		ArgocdURL:            envOr("ARGOCD_URL", "http://argocd-server.argocd.svc.cluster.local:80"),
		// CHG-2026-04-29-DOGFOOD iter 9 — MUST include scheme. The s3
		// uploader composes the URL as "<endpoint>/<bucket>/<key>" and
		// `http.NewRequest` rejects URLs without a scheme with the
		// opaque "unsupported protocol scheme" error. Live local
		// dogfood discovered this when the API silently swallowed the
		// upload error and returned 200 to the CLI, then the build
		// pipeline failed downstream because the bundle was missing.
		MinIOEndpoint:             envOr("MINIO_ENDPOINT", objectStoreDefault(awsRole, "http://minio.loop-runtime-system.svc.cluster.local:9000")),
		MinIOCrossClusterEndpoint: envOr("MINIO_CROSS_CLUSTER_ENDPOINT", ""),
		SourceBucket:              envOr("SOURCE_BUCKET", "loop-runtime-builds"),
		StaticAssetsBucket:        os.Getenv("STATIC_ASSETS_BUCKET"),
		RegistryURL:               os.Getenv("REGISTRY_URL"),
		RegistryInsecure:          os.Getenv("REGISTRY_INSECURE") == "true",

		// Cosign keyless config (M2 T8.0, v1.1 EC-3 of plan 2026-05-27-M07-to-3-85)
		// Defaults preserve keyed mode (safe regression). Operator sets LOOP_RUNTIME_COSIGN_KEYLESS=true
		// AFTER Sigstore stack provisioned em build cluster.
		CosignKeyless:       envBool("LOOP_RUNTIME_COSIGN_KEYLESS", false),
		CosignAttestEnabled: envBool("LOOP_RUNTIME_COSIGN_ATTEST_ENABLED", false),
		// T1.2 CR-1 fix: explicit env opt-in for SCT-skip flag (LOCAL only)
		CosignInsecureSkipSCT:   envBool("LOOP_RUNTIME_COSIGN_INSECURE_SKIP_SCT_VERIFY", false),
		CosignTUFRootPinned:     envBool("LOOP_RUNTIME_COSIGN_TUF_ROOT_PINNED", false),
		CosignFulcioURL:         os.Getenv("LOOP_RUNTIME_FULCIO_URL"),
		CosignRekorURL:          os.Getenv("LOOP_RUNTIME_REKOR_URL"),
		WorkloadIngressURL:      os.Getenv("WORKLOAD_INGRESS_URL"),
		BaseDomain:              envOr("BASE_DOMAIN", "loop-runtime.local"),
		PreviewPublicDomain:     os.Getenv("LOOP_RUNTIME_PREVIEW_PUBLIC_DOMAIN"),
		PublicDomain:            os.Getenv("LOOP_RUNTIME_PUBLIC_DOMAIN"),
		ArtifactsHost:           os.Getenv("LOOP_RUNTIME_ARTIFACTS_HOST"),
		ArtifactsFrameAncestors: envOr("LOOP_RUNTIME_ARTIFACTS_FRAME_ANCESTORS", os.Getenv("CORS_ALLOWED_ORIGIN")),
		GrafanaBaseURL:          os.Getenv("LOOP_RUNTIME_GRAFANA_BASE_URL"),
		ClusterIssuer:           os.Getenv("LOOP_RUNTIME_CLUSTER_ISSUER"),
		CustomDomainTLS:         os.Getenv("LOOP_RUNTIME_CUSTOM_DOMAIN_TLS"),
		PrometheusAddress:       os.Getenv("LOOP_RUNTIME_PROMETHEUS_ADDRESS"),
		ProgressiveDelivery:     progressiveDeliveryEnabled(os.Getenv("LOOP_RUNTIME_PROGRESSIVE_DELIVERY")),
		LeanResources:           leanResourcesEnabled(os.Getenv("LOOP_RUNTIME_LEAN_RESOURCES")),
		CanaryPausePercent:      l.percent("LOOP_RUNTIME_CANARY_PAUSE_PERCENT", 100),

		DataPlanePollerEnabled:       envBool("LOOP_RUNTIME_DATA_PLANE_POLLER_ENABLED", false),
		DataPlanePollerPrometheusURL: os.Getenv("LOOP_RUNTIME_DATA_PLANE_POLLER_PROMETHEUS_URL"),
		DataPlanePollerInterval:      l.duration("LOOP_RUNTIME_DATA_PLANE_POLLER_INTERVAL", 30*time.Second),

		// Credentials
		GiteaToken:          os.Getenv("GITEA_TOKEN"),
		ArgocdToken:         os.Getenv("ARGOCD_TOKEN"),
		MinIOAccessKey:      envOr("MINIO_ACCESS_KEY", objectStoreDefault(awsRole, devDefaultMinIOAccessKey)),
		MinIOSecretKey:      envOr("MINIO_SECRET_KEY", objectStoreDefault(awsRole, devDefaultMinIOSecretKey)),
		ArgoCallbackSecret:  os.Getenv("LOOP_RUNTIME_ARGO_CALLBACK_SECRET"),
		BootstrapSecret:     envOr("LOOP_RUNTIME_BOOTSTRAP_SECRET", devDefaultBootstrapSecret),
		SecretEncryptionKey: os.Getenv("LOOP_RUNTIME_SECRET_ENCRYPTION_KEY"), // SEC-001: empty = no encryption (dev only)

		// T2.5 of plan 2026-06-10-j22-openbao-transit-eso-sync v1.2 —
		// OpenBao transit credentials (per D6 ADR fail-loud refusal).
		OpenBaoTransitEnabled: envOr("OPENBAO_TRANSIT_ENABLED", "false") == "true",
		OpenBaoVaultAddr:      os.Getenv("OPENBAO_VAULT_ADDR"),
		OpenBaoVaultRoleID:    os.Getenv("OPENBAO_VAULT_ROLE_ID"),
		OpenBaoVaultSecretID:  os.Getenv("OPENBAO_VAULT_SECRET_ID"),
		OpenBaoSPKIPinSHA256:  os.Getenv("OPENBAO_SPKI_PIN_SHA256"),

		// Argo Workflows
		ArgoNamespace: envOr("ARGO_NAMESPACE", "argo"),

		// Circuit Breaker
		CBKey:            envOr("CB_KEY", "argocd"),
		CBOpenThreshold:  l.int("CB_OPEN_THRESHOLD", 3),
		CBCloseThreshold: l.int("CB_CLOSE_THRESHOLD", 2),
		CBRetryInterval:  l.duration("CB_RETRY_INTERVAL", 30*time.Second),

		// ArgoCD Sync
		ArgocdPollInterval: l.duration("ARGOCD_POLL_INTERVAL", 10*time.Second),
		ArgocdSyncTimeout:  l.duration("ARGOCD_SYNC_TIMEOUT", 300*time.Second),
		ArgocdInsecure:     os.Getenv("ARGOCD_INSECURE") == "true",

		// SSE
		SSEHeartbeatInterval:    l.duration("SSE_HEARTBEAT_INTERVAL", 15*time.Second),
		SSEPollInterval:         l.duration("SSE_POLL_INTERVAL", 1*time.Second),
		SSESafetyTimeout:        l.duration("SSE_SAFETY_TIMEOUT", 5*time.Minute),
		SSEMaxConcurrentStreams: l.int("SSE_MAX_CONCURRENT_STREAMS", 200),

		// Auth
		AuthCacheTTL: l.duration("AUTH_CACHE_TTL", 5*time.Minute),

		// Source Upload
		MaxBundleSize:      int64(l.int("SOURCE_MAX_BUNDLE_SIZE", 500*1024*1024)),
		MultipartMaxMemory: int64(l.int("SOURCE_MULTIPART_MAX_MEMORY", 32<<20)),

		// Build Reaper (spec §5.1)
		BuildQueueTimeout:     l.duration("BUILD_QUEUE_TIMEOUT", 5*time.Minute),
		BuildRunningTimeout:   l.duration("BUILD_RUNNING_TIMEOUT", 30*time.Minute),
		BuildReleasingTimeout: l.duration("BUILD_RELEASING_TIMEOUT", 10*time.Minute),
		BuildCancelTimeout:    l.duration("BUILD_CANCEL_TIMEOUT", 60*time.Second),
		BuildReaperInterval:   l.duration("BUILD_REAPER_INTERVAL", 30*time.Second),

		// Release Reaper (spec §5.2)
		ReleaseReadyTimeout:   l.duration("RELEASE_READY_TIMEOUT", 5*time.Minute),
		ReleasePendingTimeout: l.duration("RELEASE_PENDING_TIMEOUT", 6*time.Minute),
		ReleaseReaperInterval: l.duration("RELEASE_REAPER_INTERVAL", 30*time.Second),

		// Build Reconcile Loop (C-01 fix): polls Argo Workflow CRDs every 5s
		ReconcileInterval: l.duration("BUILD_RECONCILE_INTERVAL", 5*time.Second),

		// Loki (build log aggregation)
		LokiURL: envOr("LOKI_URL", "http://loki.monitoring:3100"),

		// Cloudflare (edge route KV + Zone Management)
		CFAPIToken:       os.Getenv("CF_API_TOKEN"),
		CFAccountID:      os.Getenv("CF_ACCOUNT_ID"),
		CFKVNamespaceID:  os.Getenv("CF_KV_NAMESPACE_ID"),
		CFZoneManagement: os.Getenv("CF_ZONE_MANAGEMENT") == "true",

		// CORS
		CORSAllowedOrigin: os.Getenv("CORS_ALLOWED_ORIGIN"),

		// JWT Authentication (Sprint 11 — when set, enables dual JWT + PAT validation)
		JWKSEndpoint: os.Getenv("JWKS_URL"),
		JWTIssuer:    os.Getenv("JWT_ISSUER"),

		// Roadmap 02 — API Loop Extraction. When true, the API does not run
		// any background loops (controller binary runs them instead).
		DisableLegacyLoops: os.Getenv("LOOP_RUNTIME_DISABLE_LEGACY_LOOPS") == "true",

		PprofEnabled: pprofEnabled(os.Getenv("LOOP_RUNTIME_PPROF_ENABLED")),
		PprofAddr:    envOr("LOOP_RUNTIME_PPROF_ADDR", ":6060"),
		CellGateway: CellGatewayConfig{
			Addr:             os.Getenv("LOOP_RUNTIME_CELL_GATEWAY_ADDR"),
			CertFile:         os.Getenv("LOOP_RUNTIME_CELL_GATEWAY_CERT_FILE"),
			KeyFile:          os.Getenv("LOOP_RUNTIME_CELL_GATEWAY_KEY_FILE"),
			ClientCAFile:     os.Getenv("LOOP_RUNTIME_CELL_GATEWAY_CLIENT_CA_FILE"),
			TrustDomain:      os.Getenv("LOOP_RUNTIME_CELL_GATEWAY_TRUST_DOMAIN"),
			Lease:            l.duration("LOOP_RUNTIME_CELL_GATEWAY_LEASE", 60*time.Second),
			MaxBatch:         l.int("LOOP_RUNTIME_CELL_GATEWAY_MAX_BATCH", 16),
			MaxConnectionAge: l.duration("LOOP_RUNTIME_CELL_GATEWAY_MAX_CONNECTION_AGE", 5*time.Minute),
		},
		EnvReadinessChecker:              os.Getenv("LOOP_RUNTIME_ENV_READINESS_CHECKER") == "true",
		BrokerToken:                      os.Getenv("LOOP_RUNTIME_BROKER_TOKEN"),
		BrokerTokens:                     os.Getenv("LOOP_RUNTIME_BROKER_TOKENS"),
		EdgeRouteToken:                   os.Getenv("LOOP_RUNTIME_EDGE_ROUTE_TOKEN"),
		PlanLimitsReaders:                listEnv("LOOP_RUNTIME_PLAN_LIMITS_READERS"),
		TenantProvisioners:               listEnv("LOOP_RUNTIME_TENANT_PROVISIONERS"),
		PlatformEventSourcesJSON:         os.Getenv("LOOP_RUNTIME_PLATFORM_EVENT_SOURCES"),
		EdgeKVSARN:                       os.Getenv("LOOP_RUNTIME_EDGE_KVS_ARN"),
		EdgeCanaryCells:                  os.Getenv("LOOP_RUNTIME_EDGE_CANARY_CELLS"),
		TenantRegistryECR:                os.Getenv("LOOP_RUNTIME_TENANT_REGISTRY_ECR") == "true",
		TenantRegistryRoleARN:            os.Getenv("LOOP_RUNTIME_TENANT_REGISTRY_ROLE_ARN"),
		TenantRegistrySessionSeconds:     l.int("LOOP_RUNTIME_TENANT_REGISTRY_SESSION_SECONDS", 3600),
		TenantRegistryKMSKeyARN:          os.Getenv("LOOP_RUNTIME_TENANT_REGISTRY_KMS_KEY_ARN"),
		TenantRegistryUntaggedExpireDays: l.int("LOOP_RUNTIME_TENANT_REGISTRY_UNTAGGED_EXPIRE_DAYS", 7),
		TenantRegistryKeepTaggedCount:    l.int("LOOP_RUNTIME_TENANT_REGISTRY_KEEP_TAGGED_COUNT", 10),
		BuildRegistryConfig:              os.Getenv("LOOP_RUNTIME_BUILD_REGISTRY_CONFIG"),
		RegistrySweepDryRun:              os.Getenv("LOOP_RUNTIME_REGISTRY_SWEEP_DRY_RUN") != "false",
		TenantDeletionGracePeriod:        l.positiveDuration("LOOP_RUNTIME_TENANT_DELETION_GRACE_PERIOD", 24*time.Hour),
		TrustedProxyCIDRs:                os.Getenv("LOOP_RUNTIME_TRUSTED_PROXY_CIDRS"),
		BillingUpgradeURL:                os.Getenv("BILLING_UPGRADE_URL"),
		BillingStanding:                  l.billingStanding("LOOP_RUNTIME_BILLING_GRACE_PERIOD", 14*24*time.Hour),

		// Roadmap 07 — Backpressure & Admission Control.
		AdmissionControl:             os.Getenv("LOOP_RUNTIME_ADMISSION_CONTROL") == "true",
		MaxConcurrentBuildsPerCell:   l.int("MAX_CONCURRENT_BUILDS_PER_CELL", 20),
		MaxTenantsPerCell:            l.int("MAX_TENANTS_PER_CELL", 5000),
		MaxConcurrentBuildsPerTenant: l.int("MAX_CONCURRENT_BUILDS_PER_TENANT", 3),
		PGCircuitBreakerThresholdPct: l.int("PG_CIRCUIT_BREAKER_THRESHOLD_PCT", 90),

		// Scale 50k plan — Phase 0.2 feature flag (Phase 0.3 multi-cell is
		// no longer toggle-gated; see CHG-2026-04-30-DELETE-SINGLE-CELL).
		UsePGClaims: os.Getenv("LOOP_RUNTIME_USE_PG_CLAIMS") == "true",

		// WS.1: Service auth secret rotation monitoring.
		ServiceAuthSecretCreatedAt: envTime("LOOP_RUNTIME_SERVICE_AUTH_SECRET_CREATED_AT"),

		// KEDA scale-to-zero feature gate.
		KEDAEnabled: os.Getenv("LOOP_RUNTIME_KEDA_ENABLED") == "true",
	}
	if legacy := os.Getenv("MAX_BUILDS_PER_TENANT"); legacy != "" {
		if n := l.int("MAX_BUILDS_PER_TENANT", 0); n != 0 && n != cfg.MaxConcurrentBuildsPerTenant {
			l.errs = append(l.errs, fmt.Errorf(
				"MAX_BUILDS_PER_TENANT=%d disagrees with MAX_CONCURRENT_BUILDS_PER_TENANT=%d: they are one limit; "+
					"set MAX_CONCURRENT_BUILDS_PER_TENANT and remove MAX_BUILDS_PER_TENANT", n, cfg.MaxConcurrentBuildsPerTenant))
		}
	}
	cfg.ObjectStoreAWSCredentials = awsRole && cfg.MinIOAccessKey == "" && cfg.MinIOSecretKey == ""
	// The local k3d registry exists only in development; elsewhere an unset REGISTRY_URL
	// is an error in Validate, not a push to a host that does not exist.
	if cfg.RegistryURL == "" && cfg.Env == "development" {
		cfg.RegistryURL = "k3d-loop-runtime-registry:5000/loop-runtime-tenants"
	}
	// The development callback secret is public, so only explicit local development
	// falls back to it. Anywhere else an unset secret stays empty and Validate refuses it.
	if cfg.ArgoCallbackSecret == "" && cfg.Env == "development" {
		cfg.ArgoCallbackSecret = devDefaultArgoCallbackSecret
	}
	if cfg.GitHubWebhookWorkers < 1 || cfg.GitHubWebhookWorkers > maxGitHubWebhookWorkers {
		l.errs = append(l.errs, fmt.Errorf("GITHUB_WEBHOOK_WORKERS=%d: between 1 and %d workers process GitHub webhook deliveries", cfg.GitHubWebhookWorkers, maxGitHubWebhookWorkers))
	}
	cfg.DeliveryPlane = l.deliveryPlane()
	cfg.loadErrors = l.errs
	cfg.loaded = true
	return cfg
}

// hasAWSWebIdentity reports whether the process runs with an IRSA role: EKS
// injects AWS_ROLE_ARN and the projected token file into the pod of a
// ServiceAccount annotated with eks.amazonaws.com/role-arn.
func hasAWSWebIdentity() bool {
	return os.Getenv("AWS_ROLE_ARN") != "" && os.Getenv("AWS_WEB_IDENTITY_TOKEN_FILE") != ""
}

// objectStoreDefault is the in-cluster object store default, or nothing when
// the pod has an IRSA role and the object store is AWS S3.
func objectStoreDefault(awsRole bool, inCluster string) string {
	if awsRole {
		return ""
	}
	return inCluster
}

// Validate logs warnings about insecure defaults and returns an error for
// security violations in production that must not be ignored.
// Called after Load() to surface non-production configuration (C-03).
// validEnvs is the canonical LOOP_RUNTIME_ENV allowlist. Sprint A T2.1 (closes
// sec-008 / CR-1 partial of MEET-2026-05-28-001): any LOOP_RUNTIME_ENV value not
// in this set is rejected at startup. Prevents case-bypass like
// LOOP_RUNTIME_ENV=Production silently degrading to non-prod IsProduction()
// behavior (case-sensitive == compare). EC-8 ordering: this check runs
// EARLY in Validate() so all subsequent IsProduction() gates can assume
// a canonical value.
var validEnvs = map[string]bool{
	"development": true,
	"staging":     true,
	"production":  true,
}

// isValidEnv returns true iff s is a canonical LOOP_RUNTIME_ENV value. Exact
// string match — NO case-fold, NO trim. A typo or case variant
// (Production, prod, " production") fails fast at startup. Adding a new
// env (e.g. "drill") requires updating this map + Validate() tests +
// auditing every IsProduction() call site for whether the new env needs
// near-prod treatment — explicit governance gate per plan ADR D2.
func isValidEnv(s string) bool {
	return validEnvs[s]
}

// Validate runs the full configuration validation chain. T4.1 of plan
// 2026-06-11-code-review-remediation v1.2 + ADR D6 — decomposed from the
// pre-refactor CC=46 monolith into named sub-validators per concern.
// Each helper is independently testable and stays well under CC=10.
//
// Order matters: earlier checks establish invariants (e.g. c.Env is
// valid) that later checks assume. Mirrors the pre-refactor order
// verbatim so behavior is byte-identical for the existing test suite.
// maxGitHubWebhookWorkers bounds GITHUB_WEBHOOK_WORKERS: past it, a pod's
// workers would take more connections than any pool here gives the API.
const maxGitHubWebhookWorkers = 64

// ValidateGitHubWebhookWorkers refuses more webhook workers than the database
// pool can serve: each holds a connection while it runs. Only the process that
// runs them calls it (the API, with webhooks on); the controller loads the same
// configuration and runs none (#879).
func (c Config) ValidateGitHubWebhookWorkers() error {
	if c.DBMaxConns > 0 && c.GitHubWebhookWorkers >= int(c.DBMaxConns) {
		return fmt.Errorf("GITHUB_WEBHOOK_WORKERS (%d) must be below DB_MAX_CONNS (%d): each worker holds a database connection while it runs", c.GitHubWebhookWorkers, c.DBMaxConns)
	}
	return nil
}

func (c Config) Validate() error {
	if len(c.loadErrors) > 0 {
		return fmt.Errorf("config: unparseable environment variables: %w", errors.Join(c.loadErrors...))
	}
	if err := c.validateEnv(); err != nil {
		return err
	}
	if err := c.validateProgressiveDelivery(); err != nil {
		return err
	}
	if err := validateServiceAccounts("LOOP_RUNTIME_PLAN_LIMITS_READERS", c.PlanLimitsReaders); err != nil {
		return err
	}
	if err := validateServiceAccounts("LOOP_RUNTIME_TENANT_PROVISIONERS", c.TenantProvisioners); err != nil {
		return err
	}
	if _, err := c.PlatformEventSources(); err != nil {
		return err
	}
	if err := c.validateEnvBlocklistMode(); err != nil {
		return err
	}
	if err := c.validateClusterIssuer(); err != nil {
		return err
	}
	if err := c.validateCustomDomainTLS(); err != nil {
		return err
	}
	if err := c.CellGateway.validate(); err != nil {
		return err
	}
	if err := c.validateTenantRegistrySession(); err != nil {
		return err
	}
	if err := c.validateRegistryURLs(); err != nil {
		return err
	}
	if err := c.validateTimeouts(); err != nil {
		return err
	}
	if err := c.validateSecretEncryptionKey(); err != nil {
		return err
	}
	if err := c.validateTLSPosture(); err != nil {
		return err
	}
	if err := c.validateArgoCallbackSecret(); err != nil {
		return err
	}
	if err := c.validateProductionCredentials(); err != nil {
		return err
	}
	if err := c.validateCORS(); err != nil {
		return err
	}
	if err := c.validateDatabaseSSL(); err != nil {
		return err
	}
	if err := c.validateDataPlanePoller(); err != nil {
		return err
	}
	if err := c.validateBrokerTokens(); err != nil {
		return err
	}
	c.logFeatureGates()
	if err := c.validateOpenBaoTransit(); err != nil {
		return err
	}
	c.logCryptoMode()
	return nil
}

// validateDataPlanePoller refuses an enabled readiness poller it could not
// run: no Prometheus, a Prometheus address that is not an absolute http(s)
// URL, or an interval that would never tick.
func (c Config) validateDataPlanePoller() error {
	if !c.DataPlanePollerEnabled {
		return nil
	}
	if c.DataPlanePollerPrometheusURL == "" {
		return fmt.Errorf("LOOP_RUNTIME_DATA_PLANE_POLLER_ENABLED=true requires LOOP_RUNTIME_DATA_PLANE_POLLER_PROMETHEUS_URL")
	}
	u, err := url.Parse(c.DataPlanePollerPrometheusURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("LOOP_RUNTIME_DATA_PLANE_POLLER_PROMETHEUS_URL=%q must be an absolute http(s) URL", c.DataPlanePollerPrometheusURL)
	}
	if c.DataPlanePollerInterval <= 0 {
		return fmt.Errorf("LOOP_RUNTIME_DATA_PLANE_POLLER_INTERVAL=%s must be positive", c.DataPlanePollerInterval)
	}
	return nil
}

// validateEnv enforces the LOOP_RUNTIME_ENV allowlist (Sprint A T2.1, closes
// sec-008). MUST run first — all downstream IsProduction() checks
// trust c.Env after this gate.
// ErrDirectDeliveryRefused is the refusal of LOOP_RUNTIME_PROGRESSIVE_DELIVERY=false.
// Without progressive delivery the renderer scales an autoscaled app with its canonical
// ScaledObject, and the delivery path that runs today cannot move an app from the HPA of its
// own it had before: KEDA's admission webhook refuses the ScaledObject while that HPA exists,
// and Argo CD prunes the HPA only after (PruneLast). The refusal goes when the cell operator
// prunes the conflicting autoscaler before it creates the new one (#1212).
var ErrDirectDeliveryRefused = errors.New("LOOP_RUNTIME_PROGRESSIVE_DELIVERY=false is refused until the cell operator prunes before it creates (#1212)")

// validateProgressiveDelivery refuses to start a process loaded without progressive delivery
// (#1212). Both binaries that render (the API and the controller) validate what Load returns.
func (c Config) validateProgressiveDelivery() error {
	if c.loaded && !c.ProgressiveDelivery {
		return ErrDirectDeliveryRefused
	}
	return nil
}

func (c Config) validateEnv() error {
	if c.Env == "" {
		return fmt.Errorf("LOOP_RUNTIME_ENV is not set; set it to development, staging or production (only development allows the public development defaults)")
	}
	if !isValidEnv(c.Env) {
		return fmt.Errorf("LOOP_RUNTIME_ENV=%q invalid; allowed: development, staging, production", c.Env)
	}
	return nil
}

// validateTenantRegistrySession refuses an ECR tenant registry without the tenant-registry
// role, and a session that a build's push credential could outlive: the credential is
// minted when the build is submitted and must stay valid through the image step's deadline
// and the margin.
func (c Config) validateTenantRegistrySession() error {
	if !c.TenantRegistryECR {
		return nil
	}
	if c.TenantRegistryRoleARN == "" {
		return fmt.Errorf("LOOP_RUNTIME_TENANT_REGISTRY_ROLE_ARN is required with LOOP_RUNTIME_TENANT_REGISTRY_ECR=true: the API acts on tenant repositories only through sessions of that role")
	}
	session := time.Duration(c.TenantRegistrySessionSeconds) * time.Second
	// A push credential needs a session that still has the deadline plus the margin left, so a
	// fresh session must last longer than that.
	if need := buildlimits.StepDeadline + buildlimits.CredentialMargin; session <= need {
		return fmt.Errorf("LOOP_RUNTIME_TENANT_REGISTRY_SESSION_SECONDS=%d (%s) is not longer than a build's deadline (%s) plus the credential margin (%s): a push credential would expire during the build",
			c.TenantRegistrySessionSeconds, session, buildlimits.StepDeadline, buildlimits.CredentialMargin)
	}
	// The API assumes the role from its own role session: AWS caps a chained session at one hour.
	if session > time.Hour {
		return fmt.Errorf("LOOP_RUNTIME_TENANT_REGISTRY_SESSION_SECONDS=%d is longer than the one hour AWS allows a session assumed from another role session", c.TenantRegistrySessionSeconds)
	}
	if c.TenantRegistryUntaggedExpireDays < 1 {
		return fmt.Errorf("LOOP_RUNTIME_TENANT_REGISTRY_UNTAGGED_EXPIRE_DAYS=%d: ECR expires untagged images after at least 1 day", c.TenantRegistryUntaggedExpireDays)
	}
	if c.TenantRegistryKeepTaggedCount < 1 {
		return fmt.Errorf("LOOP_RUNTIME_TENANT_REGISTRY_KEEP_TAGGED_COUNT=%d: a tenant repository keeps at least 1 tagged image", c.TenantRegistryKeepTaggedCount)
	}
	return nil
}

// validateRegistryURLs rejects registry hosts that would break the
// buildkitd.toml the build step writes them into (a quote, backslash or line
// break ends or injects a TOML table header).
// validateEnvBlocklistMode refuses an unknown mode, and warn in production:
// the blocklist is what stops a tenant setting LD_PRELOAD or PATH on its
// own process.
func (c Config) validateEnvBlocklistMode() error {
	switch c.EnvBlocklistMode {
	case "", "enforce": // the zero value is the safe default
		return nil
	case "warn":
		if c.IsProduction() {
			return fmt.Errorf("config: LOOP_RUNTIME_ENV_BLOCKLIST_MODE=warn is not allowed in production")
		}
		return nil
	default:
		return fmt.Errorf("config: LOOP_RUNTIME_ENV_BLOCKLIST_MODE=%q must be enforce or warn", c.EnvBlocklistMode)
	}
}

func (c Config) validateRegistryURLs() error {
	// An install without a delivery plane builds nothing, so it has no tenant registry.
	if c.RegistryURL == "" && c.Env != "development" && c.HasDeliveryPlane() {
		return fmt.Errorf("REGISTRY_URL is required in %s: the registry builds push tenant images to, host[:port][/prefix]", c.Env)
	}
	if strings.ContainsAny(c.RegistryURL, "\"\\\r\n") {
		return fmt.Errorf("REGISTRY_URL=%q contains a quote, backslash or line break; it must be host[:port][/prefix]", c.RegistryURL)
	}
	if c.RegistryURL != "" {
		if _, err := naming.ParseTenantRegistry(c.RegistryURL); err != nil {
			return fmt.Errorf("REGISTRY_URL: %w", err)
		}
	}
	return nil
}

// validateClusterIssuer requires an explicit LOOP_RUNTIME_CLUSTER_ISSUER per
// MEET-2026-04-23-058 B14 — no in-code default to avoid the invisible-
// default footgun.
func (c Config) validateClusterIssuer() error {
	if c.ClusterIssuer == "" {
		return fmt.Errorf("LOOP_RUNTIME_CLUSTER_ISSUER is required (prod: letsencrypt-prod, dev: loop-runtime-ca-issuer)")
	}
	return nil
}

// validateCustomDomainTLS requires LOOP_RUNTIME_CUSTOM_DOMAIN_TLS to be "cell" or "edge",
// with no default: where the edge serves custom domains, a missing or misspelt value would
// keep asking the cell for certificates nothing can issue, and every custom domain would
// answer 404 (#991).
func (c Config) validateCustomDomainTLS() error {
	switch c.CustomDomainTLS {
	case "cell", "edge":
		return nil
	}
	return fmt.Errorf("LOOP_RUNTIME_CUSTOM_DOMAIN_TLS is %q: set edge where loop-edge terminates TLS for custom domains, or cell where the cell's Traefik does", c.CustomDomainTLS)
}

// CustomDomainTLSAtEdge reports whether loop-edge terminates TLS for custom domains.
func (c Config) CustomDomainTLSAtEdge() bool {
	return c.CustomDomainTLS == "edge"
}

// validateTimeouts runs MEET-2026-03-31-023 T2-13 cross-field
// timeout-ordering rules. Hard errors in production for release/sync
// inversion (would reap before sync completes); soft warn for build
// queue/run inversion (unusual but functional).
func (c Config) validateTimeouts() error {
	if c.DBMaxConns > 0 && c.DBMinConns > 0 && c.DBMaxConns < c.DBMinConns {
		return fmt.Errorf("DB_MAX_CONNS (%d) must be >= DB_MIN_CONNS (%d)", c.DBMaxConns, c.DBMinConns)
	}
	if c.ReleasePendingTimeout > 0 && c.ArgocdSyncTimeout > 0 && c.ReleasePendingTimeout < c.ArgocdSyncTimeout {
		if c.IsProduction() {
			return fmt.Errorf("RELEASE_PENDING_TIMEOUT (%s) must be >= ARGOCD_SYNC_TIMEOUT (%s) — releases will be reaped before sync completes",
				c.ReleasePendingTimeout, c.ArgocdSyncTimeout)
		}
		slog.Warn("RELEASE_PENDING_TIMEOUT is less than ARGOCD_SYNC_TIMEOUT — releases may be reaped before ArgoCD sync completes",
			"release_pending_timeout", c.ReleasePendingTimeout, "argocd_sync_timeout", c.ArgocdSyncTimeout)
	}
	if c.BuildRunningTimeout > 0 && c.BuildQueueTimeout > 0 && c.BuildRunningTimeout < c.BuildQueueTimeout {
		slog.Warn("BUILD_RUNNING_TIMEOUT is less than BUILD_QUEUE_TIMEOUT — unusual configuration",
			"running_timeout", c.BuildRunningTimeout, "queue_timeout", c.BuildQueueTimeout)
	}
	return nil
}

// validateArgoCallbackSecret refuses to start outside local development without a
// callback secret of the environment's own. The Argo CD callback endpoint trusts
// whoever presents this secret, and the development value is published in the
// repository.
func (c Config) validateArgoCallbackSecret() error {
	// No Argo runs where there is no delivery plane, and the callback route is not served.
	if !c.HasDeliveryPlane() {
		return nil
	}
	if c.Env == "development" {
		if c.ArgoCallbackSecret == devDefaultArgoCallbackSecret {
			slog.Warn("using the development Argo callback secret, which is only acceptable for local development")
		}
		return nil
	}
	if c.ArgoCallbackSecret == "" {
		return fmt.Errorf("LOOP_RUNTIME_ARGO_CALLBACK_SECRET is required when LOOP_RUNTIME_ENV=%s; only development may run without one", c.Env)
	}
	if c.ArgoCallbackSecret == devDefaultArgoCallbackSecret {
		return fmt.Errorf("LOOP_RUNTIME_ARGO_CALLBACK_SECRET is the public development value, which is refused when LOOP_RUNTIME_ENV=%s; set a secret of this environment's own", c.Env)
	}
	return nil
}

// validateSecretEncryptionKey enforces SEC-001: the encryption key is
// mandatory in production.
func (c Config) validateSecretEncryptionKey() error {
	if c.SecretEncryptionKey == "" {
		if c.IsProduction() {
			return fmt.Errorf("LOOP_RUNTIME_SECRET_ENCRYPTION_KEY is required in production — secrets must be encrypted at rest")
		}
		slog.Warn("LOOP_RUNTIME_SECRET_ENCRYPTION_KEY not set — secrets stored in plaintext (only acceptable for local development)")
	}
	return nil
}

// validateTLSPosture rejects insecure TLS knobs in production. Three
// branches that share the same prod-gating shape (SEC-2 ArgoCD,
// REVIEW-BLOCKER-2 registry, MEET-2026-05-28-001 CR-1 cosign).
func (c Config) validateTLSPosture() error {
	if c.ArgocdInsecure && c.IsProduction() {
		return fmt.Errorf("ARGOCD_INSECURE=true is forbidden in production — TLS verification must be enabled")
	}
	if c.RegistryInsecure && c.IsProduction() {
		return fmt.Errorf("REGISTRY_INSECURE=true is forbidden in production — registry TLS verification must be enabled")
	}
	if c.CosignInsecureSkipSCT && c.IsProduction() && !c.CosignTUFRootPinned {
		return fmt.Errorf("LOOP_RUNTIME_COSIGN_INSECURE_SKIP_SCT_VERIFY=true requires LOOP_RUNTIME_COSIGN_TUF_ROOT_PINNED=true in production — SCT verification skip without TUF root is a supply-chain compromise vector")
	}
	return nil
}

// validateProductionCredentials rejects the dev-default sentinels in
// production (H4). Without these gates a misconfigured deploy would
// silently use the constants at the top of this file.
func (c Config) validateProductionCredentials() error {
	if !c.IsProduction() {
		return nil
	}
	if c.HasDeliveryPlane() {
		if err := c.validateObjectStoreCredentials(); err != nil {
			return err
		}
		if err := c.refuseDevelopmentObjectStoreKey(); err != nil {
			return err
		}
	}
	if c.BootstrapSecret == devDefaultBootstrapSecret {
		return fmt.Errorf("LOOP_RUNTIME_BOOTSTRAP_SECRET using default dev value in production — override via LOOP_RUNTIME_BOOTSTRAP_SECRET env var")
	}
	return nil
}

// refuseDevelopmentObjectStoreKey refuses the published development MinIO key in production.
// An install without a delivery plane stores no source and never signs with it.
func (c Config) refuseDevelopmentObjectStoreKey() error {
	if c.MinIOAccessKey == devDefaultMinIOAccessKey {
		return fmt.Errorf("MINIO_ACCESS_KEY using default dev credentials in production — override via MINIO_ACCESS_KEY env var")
	}
	if c.MinIOSecretKey == devDefaultMinIOSecretKey {
		return fmt.Errorf("MINIO_SECRET_KEY using default dev credentials in production — override via MINIO_SECRET_KEY env var")
	}
	return nil
}

// validateObjectStoreCredentials requires, in production, one way to sign
// object store requests: a complete static key pair, or none and the AWS
// credential chain of an IRSA role.
func (c Config) validateObjectStoreCredentials() error {
	switch {
	case c.MinIOAccessKey != "" && c.MinIOSecretKey == "":
		return fmt.Errorf("MINIO_ACCESS_KEY is set without MINIO_SECRET_KEY: set both, or neither to sign with the pod's IRSA role")
	case c.MinIOAccessKey == "" && c.MinIOSecretKey != "":
		return fmt.Errorf("MINIO_SECRET_KEY is set without MINIO_ACCESS_KEY: set both, or neither to sign with the pod's IRSA role")
	case c.MinIOAccessKey == "" && !c.ObjectStoreAWSCredentials:
		return fmt.Errorf("the object store has no credentials in production: set MINIO_ACCESS_KEY and MINIO_SECRET_KEY, or run the API with an IRSA role (AWS_ROLE_ARN and AWS_WEB_IDENTITY_TOKEN_FILE)")
	}
	return nil
}

// validateCORS requires an explicit CORS_ALLOWED_ORIGIN in production
// to prevent open-CORS deployment.
func (c Config) validateCORS() error {
	if c.CORSAllowedOrigin == "" && c.IsProduction() {
		return fmt.Errorf("CORS_ALLOWED_ORIGIN must be set in production")
	}
	return nil
}

// validateDatabaseSSL rejects sslmode=disable in DATABASE_URL +
// LOOP_RUNTIME_WORKER_DATABASE_URL in production (H1 + ADR D3 of
// 2026-06-01-p3-infra-observability-test-debt v1.1).
func (c Config) validateDatabaseSSL() error {
	if !c.IsProduction() {
		return nil
	}
	if c.DatabaseURL != "" && strings.Contains(c.DatabaseURL, "sslmode=disable") {
		return fmt.Errorf("DATABASE_URL contains sslmode=disable which is forbidden in production — use sslmode=require or sslmode=verify-full")
	}
	if c.WorkerDatabaseURL != "" && strings.Contains(c.WorkerDatabaseURL, "sslmode=disable") {
		return fmt.Errorf("LOOP_RUNTIME_WORKER_DATABASE_URL contains sslmode=disable which is forbidden in production — use sslmode=require or sslmode=verify-full")
	}
	return nil
}

// logFeatureGates emits informational logs for runtime feature gates
// the operator may want to confirm at boot (currently: KEDA scale-to-
// zero). NOT an error path — pure observability.
func (c Config) logFeatureGates() {
	if c.KEDAEnabled {
		slog.Warn("KEDA feature gate is enabled — scale-to-zero (min:0) autoscaling requests will be accepted")
	}
}

// validateOpenBaoTransit enforces T2.5 + EC-05 of plan
// 2026-06-10-j22-openbao-transit-eso-sync v1.2 — fail-loud refusal
// when OpenBao transit is enabled but credentials are incomplete.
func (c Config) validateOpenBaoTransit() error {
	if !c.OpenBaoTransitEnabled {
		return nil
	}
	if c.OpenBaoVaultAddr == "" {
		return fmt.Errorf("OPENBAO_TRANSIT_ENABLED=true requires OPENBAO_VAULT_ADDR (e.g. https://openbao.secrets-system.svc:8200)")
	}
	if c.OpenBaoVaultRoleID == "" {
		return fmt.Errorf("OPENBAO_TRANSIT_ENABLED=true requires OPENBAO_VAULT_ROLE_ID (AppRole role_id)")
	}
	if c.OpenBaoVaultSecretID == "" {
		return fmt.Errorf("OPENBAO_TRANSIT_ENABLED=true requires OPENBAO_VAULT_SECRET_ID (AppRole secret_id)")
	}
	return nil
}

// logCryptoMode emits the active crypto mode at boot per the precedence
// `transit > aes-local > plaintext`. Defense-in-depth observability so
// operators detect when they silently land on the wrong mode.
func (c Config) logCryptoMode() {
	switch {
	case c.OpenBaoTransitEnabled:
		aesIgnored := c.SecretEncryptionKey != ""
		slog.Info("crypto_mode=transit",
			"openbao_addr", c.OpenBaoVaultAddr,
			"aes_key_ignored", aesIgnored,
			"spki_pinned", c.OpenBaoSPKIPinSHA256 != "")
	case c.SecretEncryptionKey != "":
		slog.Info("crypto_mode=aes-local",
			"openbao_transit_enabled", false)
	default:
		// plaintext mode is allowed only in dev (validateSecretEncryptionKey
		// errored in prod on SecretEncryptionKey=""); emit an explicit log
		// so operators do not silently land here.
		slog.Warn("crypto_mode=plaintext",
			"openbao_transit_enabled", false,
			"aes_key_set", false,
			"reason", "neither OPENBAO_TRANSIT_ENABLED nor LOOP_RUNTIME_SECRET_ENCRYPTION_KEY set — dev-only")
	}
}

// CryptoMode returns the active secrets encryption strategy: "transit"
// (OpenBao transit), "aes-local" (LOOP_RUNTIME_SECRET_ENCRYPTION_KEY AES path),
// or "plaintext" (neither configured — dev-only).
//
// Precedence: transit > aes-local > plaintext. EC-05 absorption: caller
// uses this to decide which encryption client to wire and to gate the
// fail-loud refusal at boot.
func (c *Config) CryptoMode() string {
	if c.OpenBaoTransitEnabled {
		return "transit"
	}
	if c.SecretEncryptionKey != "" {
		return "aes-local"
	}
	return "plaintext"
}

// EffectiveWorkerDatabaseURL returns the connection string background
// loops MUST use. When LOOP_RUNTIME_WORKER_DATABASE_URL is set (the
// loop_runtime_worker non-owner role per migration 000023), RLS policies apply
// to background queries. When empty (legacy), falls back to
// DatabaseURL (loop-runtime owner role; RLS bypass — defense-in-depth gap).
//
// T3.1 of plan 2026-06-01-p3-infra-observability-test-debt v1.1 ADR D3.
// Operator-controlled rollout: ship migration first, then flip the env
// var on loop-runtime-api Deployment. Falling back to DatabaseURL keeps the
// system functional in either state.
func (c Config) EffectiveWorkerDatabaseURL() string {
	if c.WorkerDatabaseURL != "" {
		return c.WorkerDatabaseURL
	}
	return c.DatabaseURL
}

// WorkerRoleEnabled reports whether background loops are configured to
// run as the `loop_runtime_worker` non-owner role (true) vs falling back to
// the `loop-runtime` owner role (false). Used by observability to log the
// active RLS-bypass posture at startup.
func (c Config) WorkerRoleEnabled() bool {
	return c.WorkerDatabaseURL != "" && c.WorkerDatabaseURL != c.DatabaseURL
}

// GiteaCrossCluster returns the Gitea URL accessible from the build cluster.
// Falls back to the internal GiteaURL if not explicitly set.
func (c Config) GiteaCrossCluster() string {
	if c.GiteaCrossClusterURL != "" {
		return c.GiteaCrossClusterURL
	}
	return c.GiteaURL
}

// MinIOCrossCluster returns the MinIO endpoint accessible from the build cluster.
// Falls back to the internal MinIOEndpoint if not explicitly set.
func (c Config) MinIOCrossCluster() string {
	if c.MinIOCrossClusterEndpoint != "" {
		return c.MinIOCrossClusterEndpoint
	}
	return c.MinIOEndpoint
}

// IsProduction returns true when running in production mode.
func (c Config) IsProduction() bool {
	return c.Env == "production"
}

// envOr returns the environment variable value or the default.
func envOr(key, defaultValue string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultValue
}

// envLoader reads typed environment variables for Load and keeps every value
// it could not parse, so a typo stops startup (via Validate) instead of
// silently running with the default.
type envLoader struct {
	errs []error
}

// int returns the variable as an int, or defaultValue when it is unset.
func (l *envLoader) int(key string, defaultValue int) int {
	v := os.Getenv(key)
	if v == "" {
		return defaultValue
	}
	i, err := strconv.Atoi(v)
	if err != nil {
		l.errs = append(l.errs, fmt.Errorf("%s=%q is not an integer", key, v))
		return defaultValue
	}
	return i
}

// percent returns the variable as a whole percentage from 1 to 100, or defaultValue when it
// is unset.
func (l *envLoader) percent(key string, defaultValue int) int {
	p := l.int(key, defaultValue)
	if p < 1 || p > 100 {
		l.errs = append(l.errs, fmt.Errorf("%s=%d is not a percentage from 1 to 100", key, p))
		return defaultValue
	}
	return p
}

// duration returns the variable as a Go duration ("30s", "5m", "1h"), or
// defaultValue when it is unset. A bare number has no unit and is rejected.
// billingStanding reads the grace period of the billing standing policy.
func (l *envLoader) billingStanding(key string, defaultValue time.Duration) standing.Policy {
	policy, err := standing.NewPolicy(l.duration(key, defaultValue))
	if err != nil {
		l.errs = append(l.errs, fmt.Errorf("%s: %w", key, err))
	}
	return policy
}

func (l *envLoader) duration(key string, defaultValue time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return defaultValue
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		l.errs = append(l.errs, fmt.Errorf("%s=%q is not a duration such as 30s or 5m", key, v))
		return defaultValue
	}
	return d
}

// positiveDuration is duration, refusing a value that is not above zero.
func (l *envLoader) positiveDuration(key string, defaultValue time.Duration) time.Duration {
	d := l.duration(key, defaultValue)
	if d <= 0 {
		l.errs = append(l.errs, fmt.Errorf("%s=%v must be above zero", key, d))
		return defaultValue
	}
	return d
}

// envTime parses an environment variable as an RFC 3339 timestamp.
// Returns the zero value if the variable is unset or unparseable.
func envTime(key string) time.Time {
	if v := os.Getenv(key); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			return t
		}
		slog.Warn("invalid timestamp in environment variable — ignoring", "key", key, "value", v)
	}
	return time.Time{}
}

// pprofEnabled accepts exactly "true" or "1": profiling is opt-in, so any
// other spelling (including "TRUE" and "yes") leaves it off.
func pprofEnabled(v string) bool {
	return v == "true" || v == "1"
}

// progressiveDeliveryEnabled reports whether LOOP_RUNTIME_PROGRESSIVE_DELIVERY leaves
// progressive delivery on: everything but an explicit "false" or "0"
// (case-insensitive, trimmed) does, so the default is on.
func progressiveDeliveryEnabled(v string) bool {
	v = strings.ToLower(strings.TrimSpace(v))
	return v != "false" && v != "0"
}

// leanResourcesEnabled reports whether LOOP_RUNTIME_LEAN_RESOURCES turns lean resource
// defaults on: only "true" or "1" (case-insensitive, trimmed) does.
func leanResourcesEnabled(v string) bool {
	v = strings.ToLower(strings.TrimSpace(v))
	return v == "true" || v == "1"
}

// envBool parses an environment variable as bool. Accepts "true", "1", "yes" (case-insensitive)
// as true; everything else (including unset) returns defaultValue.
// Used by M2 T8.0 (v1.1 EC-3) for LOOP_RUNTIME_COSIGN_KEYLESS + LOOP_RUNTIME_COSIGN_ATTEST_ENABLED.
func envBool(key string, defaultValue bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return defaultValue
	}
	if b, err := strconv.ParseBool(v); err == nil {
		return b
	}
	slog.Warn("invalid bool in environment variable — using default", "key", key, "value", v, "default", defaultValue)
	return defaultValue
}

// EdgeCanaryCellIDs returns the cells of EdgeCanaryCells, without blanks.
func (c Config) EdgeCanaryCellIDs() []string {
	var cells []string
	for _, cell := range strings.Split(c.EdgeCanaryCells, ",") {
		if cell = strings.TrimSpace(cell); cell != "" {
			cells = append(cells, cell)
		}
	}
	return cells
}

// listEnv reads a comma-separated variable: entries trimmed, empty ones dropped. Unset is nil.
func listEnv(name string) []string {
	var out []string
	for _, item := range strings.Split(os.Getenv(name), ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// serviceAccountName is the username Kubernetes gives a service account's token.
var serviceAccountName = regexp.MustCompile(`^system:serviceaccount:[a-z0-9]([-a-z0-9]*[a-z0-9])?:[a-z0-9]([-.a-z0-9]*[a-z0-9])?$`)

// validateServiceAccounts refuses an entry of the variable name that is not a service
// account: the internal routes admit workloads only, and a typo would lock the service out
// with no error at boot.
func validateServiceAccounts(name string, accounts []string) error {
	for _, account := range accounts {
		if !serviceAccountName.MatchString(account) {
			return fmt.Errorf("config: %s: %q is not system:serviceaccount:<namespace>:<name>", name, account)
		}
	}
	return nil
}

// CellGatewayConfig is the cell gateway's listener and credentials. The files are written
// by the cell identity issuer and reloaded when they change.
type CellGatewayConfig struct {
	Addr         string
	CertFile     string
	KeyFile      string
	ClientCAFile string
	TrustDomain  string
	Lease        time.Duration
	MaxBatch     int
	// MaxConnectionAge bounds how long one cell connection is served before the cell
	// opens a new one.
	MaxConnectionAge time.Duration
}

func (g CellGatewayConfig) validate() error {
	if g.Addr == "" {
		return nil
	}
	var missing []string
	for name, v := range map[string]string{
		"LOOP_RUNTIME_CELL_GATEWAY_CERT_FILE": g.CertFile, "LOOP_RUNTIME_CELL_GATEWAY_KEY_FILE": g.KeyFile,
		"LOOP_RUNTIME_CELL_GATEWAY_CLIENT_CA_FILE": g.ClientCAFile, "LOOP_RUNTIME_CELL_GATEWAY_TRUST_DOMAIN": g.TrustDomain,
	} {
		if v == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("config: LOOP_RUNTIME_CELL_GATEWAY_ADDR is set but %s is not", strings.Join(missing, ", "))
	}
	if g.Lease < time.Second || g.MaxBatch < 1 || g.MaxBatch > 1000 {
		return fmt.Errorf("config: cell gateway lease %s must be at least 1s and max batch %d within 1 to 1000", g.Lease, g.MaxBatch)
	}
	if g.MaxConnectionAge < time.Second {
		return fmt.Errorf("config: cell gateway max connection age %s must be at least 1s", g.MaxConnectionAge)
	}
	return nil
}
