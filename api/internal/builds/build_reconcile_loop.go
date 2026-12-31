// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/getloopscale/loop-runtime/pkg/naming"
	"log/slog"
	"sync"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/processing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/events"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
)

// BuildCompletionHandler abstracts the methods that BuildReconcileLoop calls on
// the BuildOrchestrator. Decoupling via interface enables testing the reconcile
// loop independently and follows ISP (arch-cp-004).
type BuildCompletionHandler interface {
	// OnBuildCompleted handles a successful build workflow completion.
	OnBuildCompleted(ctx context.Context, buildID string, result deploycontracts.BuildCallbackRequest) error

	// RetryReleaseActivation retries Phase 2 (release activation) for a RELEASING build.
	RetryReleaseActivation(ctx context.Context, build *db.Build, result deploycontracts.BuildCallbackRequest) error

	// FindReleaseForBuild returns the most recent release for a build, or nil if none exists.
	FindReleaseForBuild(ctx context.Context, buildID string) (*db.Release, error)
}

// BuildReconcileLoopConfig configures the reconcile loop.
type BuildReconcileLoopConfig struct {
	// Interval is how often the loop polls for non-terminal builds.
	Interval time.Duration
	// RegistryURL is used to compute image references (e.g., "k3d-loop-runtime-registry:5000").
	RegistryURL string
	// BaseDomain is the base domain for app hostnames (e.g., "loop-runtime.local").
	BaseDomain string
	// ClusterIssuer is the cert-manager ClusterIssuer used for TLS Certificates.
	// B14 (MEET-2026-04-23-058): required, no fallback default. Sourced from
	// Config.ClusterIssuer (env LOOP_RUNTIME_CLUSTER_ISSUER).
	ClusterIssuer string
	// CustomDomainTLSAtEdge is Config.CustomDomainTLSAtEdge (#991).
	CustomDomainTLSAtEdge bool
	// PrometheusAddress is the Prometheus URL canary AnalysisTemplate queries
	// (argo-rollouts-progressive-delivery-plan T1.2 / D6). Empty disables
	// Prometheus-based canary analysis steps. Sourced from
	// Config.PrometheusAddress (env LOOP_RUNTIME_PROMETHEUS_ADDRESS).
	PrometheusAddress string
	// ProgressiveDelivery and LeanResources are copied into every RenderInput
	// the loop builds. Sourced from Config.ProgressiveDelivery (env
	// LOOP_RUNTIME_PROGRESSIVE_DELIVERY) and Config.LeanResources (env
	// LOOP_RUNTIME_LEAN_RESOURCES).
	ProgressiveDelivery bool
	LeanResources       bool
	// CanaryPausePercent is Config.CanaryPausePercent, copied into every RenderInput.
	CanaryPausePercent int
	// MaxConcurrent is the maximum number of builds reconciled concurrently.
	// Bounds pressure on the Kubernetes API and Argo Workflow queries.
	// Default: 10.
	MaxConcurrent int
	// MaxBuildsPerTenant limits how many builds a single tenant can have
	// processing simultaneously. Prevents one busy tenant from starving others.
	// Set from config.MaxConcurrentBuildsPerTenant, the one per-tenant limit.
	MaxBuildsPerTenant int
	// CellID scopes the loop to a single cell (roadmap 03). Empty or
	// domain.DefaultCellID means single-cell / backward-compatible behavior.
	// MEET-053 A-07: When CellLister is set, CellID is ignored and the
	// loop iterates over all cells returned by the lister each tick.
	CellID string
}

// BuildReconcileLoop continuously reconciles non-terminal builds against
// the actual Argo Workflow CRD state in the build cluster.
//
// C-01/C-03 fix: This replaces the HTTP callback and the StartupReconciler.
// Instead of the build cluster calling the API (violating the network boundary),
// the API polls the build cluster's Workflow CRDs.
//
// The control plane OBSERVES the build plane — the build plane is write-only
// for its own CRDs and artifacts. No cross-cluster HTTP from build to control.
//
// On workflow completion:
//   - Succeeded: generate manifests, push to GitOps, create Release, trigger ArgoCD sync
//   - Failed: transition build to FAILED with error from workflow status
//
// This loop also subsumes the StartupReconciler: on boot, it immediately catches up
// with any workflows that completed while the API was down.
//
// Methods are split across files:
//   - build_reconcile_loop.go: struct, New*, Start, WithPGClaims, WithCellLister, IsProcessing
//   - build_reconcile_dispatch.go: reconcile() — dispatches builds to goroutines
//   - build_reconcile_single.go: reconcileBuild() — single build state check
//   - build_reconcile_complete.go: onWorkflowSucceeded(), completeBuild(), ensureApplicationCRs()
//   - build_reconcile_retry.go: retryReleaseActivation(), failBuild()

// ApplicationCREnsurer creates LoopRuntimeApplication CRs on the mgmt cluster.
// CHG-2026-04-08-001: Wires ApplicationController to the deploy flow.
type ApplicationCREnsurer interface {
	EnsureLoopRuntimeApplication(ctx context.Context, input ApplicationCRInput) error
}

// ApplicationCRInput is the services-layer input for creating LoopRuntimeApplication CRs.
// Decoupled from the k8s package to follow DIP.
type ApplicationCRInput struct {
	TenantID    string
	Project     string
	Environment string
	AppName     string
	ServiceName string
	ServicePort int32
}

// TenantPlanLookup resolves a tenant's subscription plan and the plan's limits.
// manifests.ResolveTenantPlan reads it, the one place every render path gets the
// plan (#682) and the routes' body cap (#678) from.
type TenantPlanLookup = manifests.TenantPlanSource

type BuildReconcileLoop struct {
	buildStore  db.BuildStore
	workflow    deploycontracts.WorkflowSubmitter
	orch        BuildCompletionHandler
	locker      deploycontracts.EnvironmentLocker
	domainStore deploycontracts.CustomDomainQuerier // MEET-034: custom domains in manifests
	appCRMgr    ApplicationCREnsurer
	// planLookup answers the tenant's plan both render paths use. Required:
	// without it every build completion fails instead of deploying at the
	// wrong priority (#682).
	planLookup TenantPlanLookup
	// deliveredReleases tells a READY release of the delivery outbox, whose deploy was asked
	// for with the release, from one of GitOps waiting for its push.
	deliveredReleases DeliveredReleases
	// imageSizeCap holds each image the build pushed to the plan's size cap
	// before the release (#681). Nil when the tenant registry is not ECR
	// (local development); production wires it with the ECR registry.
	imageSizeCap ImageSizeCap
	// capacity admits what a release adds to the tenant's cell before it is
	// written to GitOps (#1027). Nil admits every release unmeasured (tests
	// and boots without a database).
	capacity   CapacityAdmitter
	eventStore interface {
		Append(ctx context.Context, buildID string, eventType string, data json.RawMessage) (int64, error)
	}
	logger *slog.Logger
	cfg    BuildReconcileLoopConfig
	// J-16 slice 3 (MEET-2026-07-04-001): deploy.failed outbox writer
	// (set via WithDeployEventStore). Nil-safe: emit skipped.
	deployEventStore store.DeployEventStore

	// sem bounds concurrent build reconciliations. Initialized once in constructor.
	// REVIEW-MOD-2: moved from per-reconcile allocation to struct field so
	// goroutines from previous ticks continue to hold semaphore slots.
	sem chan struct{}

	// active tracks build IDs currently being processed to avoid
	// duplicate processing and coordinate with BuildReaper (MOD-6 fix).
	active sync.Map

	// pgDedup is the optional PG-backed dedup layer (Phase 0.2,
	// scale-50k-plan). When non-nil and enabled, claim/release go
	// through PG for cross-replica dedup visibility. The sync.Map
	// above remains as the fast-path local check.
	pgDedup *processing.PGClaimDedup

	// cellLister returns all active cell IDs for multi-cell iteration.
	// MEET-053 A-07: When set, reconcile processes builds from ALL cells.
	cellLister deploycontracts.CellLister

	// BRC-003 fix: tracks activation attempt counts per build ID.
	// After maxActivationAttempts consecutive failures, the build is failed
	// immediately instead of waiting for the 10-minute reaper timeout.
	activationAttempts sync.Map // map[string]int

	// F-01 fix: tracks OnBuildCompleted failure count per build ID.
	// After maxCompletionAttempts failures, the build is failed to avoid
	// permanent RUNNING state when completion processing is broken.
	completionAttempts sync.Map // map[string]int
}

// NewBuildReconcileLoop creates a new BuildReconcileLoop.
func NewBuildReconcileLoop(
	buildStore db.BuildStore,
	workflow deploycontracts.WorkflowSubmitter,
	orch BuildCompletionHandler,
	locker deploycontracts.EnvironmentLocker,
	domainStore deploycontracts.CustomDomainQuerier,
	appCRMgr ApplicationCREnsurer,
	eventStore interface {
		Append(ctx context.Context, buildID string, eventType string, data json.RawMessage) (int64, error)
	},
	logger *slog.Logger,
	cfg BuildReconcileLoopConfig,
) *BuildReconcileLoop {
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = 10
	}
	if cfg.MaxBuildsPerTenant <= 0 {
		cfg.MaxBuildsPerTenant = 3
	}
	return &BuildReconcileLoop{
		buildStore:  buildStore,
		workflow:    workflow,
		orch:        orch,
		locker:      locker,
		domainStore: domainStore,
		appCRMgr:    appCRMgr,
		eventStore:  eventStore,
		logger:      logger,
		cfg:         cfg,
		sem:         make(chan struct{}, cfg.MaxConcurrent),
	}
}

// WithDeployEventStore wires the deploy.failed outbox writer (J-16 slice 3,
// MEET-2026-07-04-001). Fluent setter so existing call sites/tests are
// unaffected; the composition root sets it in production. Nil = emit skipped.
func (r *BuildReconcileLoop) WithDeployEventStore(s store.DeployEventStore) *BuildReconcileLoop {
	r.deployEventStore = s
	return r
}

// WithPGClaims attaches a PG-backed dedup layer to the reconcile loop.
// When enabled, every build claim/release goes through PG in addition
// to the local sync.Map, making the dedup state visible across
// controller replicas. This is the Phase 0.2 wiring from the scale
// plan.
//
// Call this after NewBuildReconcileLoop and before Start:
//
//	loop := NewBuildReconcileLoop(...)
//	loop.WithPGClaims(pgDedup)
//	loop.Start(ctx)
func (r *BuildReconcileLoop) WithPGClaims(dedup *processing.PGClaimDedup) {
	r.pgDedup = dedup
}

// WithCellLister enables multi-cell iteration per tick.
// MEET-053 A-07: When set, reconcile processes builds from ALL known cells
// instead of only cfg.CellID. This ensures non-default cells are not abandoned.
func (r *BuildReconcileLoop) WithCellLister(lister deploycontracts.CellLister) {
	r.cellLister = lister
}

// ImageSizeCap holds the image a build pushed to the size cap of the tenant's
// plan (#681). Check returns a refusal for an image over the cap, which it has
// already deleted from the registry with its signature unless reused is true,
// or "" for one under it; an error means the image could not be measured or
// the cap could not be read.
type ImageSizeCap interface {
	Check(ctx context.Context, tenantID string, projectRef naming.ProjectRef, app, digest string, reused bool) (refusal string, err error)
}

// WithImageSizeCap attaches the cap. backgroundloops wires imagecheck.SizeCap
// when the tenant registry is ECR.
func (r *BuildReconcileLoop) WithImageSizeCap(sizeCap ImageSizeCap) {
	r.imageSizeCap = sizeCap
}

// imageSizeRefusal checks every image of the build against the plan's size
// cap and returns the code and the reason to fail the build with, or "" when every
// image is within it. Only an image over the cap is IMAGE_SIZE_EXCEEDED; one that
// could not be measured is PLATFORM_ERROR. Reused images are checked too, as reused, so the cap refuses one
// over a smaller plan's cap without deleting what a release may run.
func (r *BuildReconcileLoop) imageSizeRefusal(ctx context.Context, build *db.Build, apps []deploycontracts.AppRelease) (events.FailureReason, string) {
	if r.imageSizeCap == nil {
		return "", ""
	}
	for _, app := range apps {
		if app.ImageDigestSHA256 == "" {
			r.logger.Error("reconcile loop: an image has no digest to measure",
				"build_id", build.ID, "app", app.Name)
			return events.FailurePlatform, fmt.Sprintf("The size of the image of app %q could not be checked: the build reported no image digest. Retry the build.", app.Name)
		}
		refusal, err := r.imageSizeCap.Check(ctx, build.TenantID, naming.ProjectRef(build.ProjectRef), app.Name, app.ImageDigestSHA256, app.ImageReused)
		if refusal != "" {
			if err != nil {
				r.logger.Error("reconcile loop: an image over the size cap was not deleted",
					"build_id", build.ID, "app", app.Name, "digest", app.ImageDigestSHA256, "error", err)
			}
			return events.FailureImageSize, refusal
		}
		if err != nil {
			r.logger.Error("reconcile loop: image size check failed",
				"build_id", build.ID, "app", app.Name, "digest", app.ImageDigestSHA256, "error", err)
			return events.FailurePlatform, fmt.Sprintf("The size of the image of app %q could not be checked against the plan's limit. Retry the build.", app.Name)
		}
	}
	return "", ""
}

// CapacityAdmitter admits a change to an environment's pods on the tenant's
// cell, reserving what it adds, or refuses it with a *placement.CapacityError.
// Implemented by *placement.RoundRobinEngine.
type CapacityAdmitter interface {
	AdmitDemand(ctx context.Context, req placement.AdmitRequest) error
}

// WithCapacity attaches the admission of each release against the tenant's
// cell (#1027).
func (r *BuildReconcileLoop) WithCapacity(capacity CapacityAdmitter) {
	r.capacity = capacity
}

// capacityRefusal admits the pods input renders on the tenant's cell and
// returns the code and the reason the build fails with when the cell cannot reach
// them, or "". Only the cell's refusal is CELL_CAPACITY_EXCEEDED; a demand or an
// admission that could not be read is PLATFORM_ERROR.
func (r *BuildReconcileLoop) capacityRefusal(ctx context.Context, build *db.Build, input manifests.RenderInput) (events.FailureReason, string) {
	if r.capacity == nil {
		return "", ""
	}
	demand, err := manifests.Demand(input)
	if err != nil {
		r.logger.Error("reconcile loop: release demand not measured", "build_id", build.ID, "error", err)
		return events.FailurePlatform, "Failed to measure the CPU and memory of the release: platform configuration error"
	}
	err = r.capacity.AdmitDemand(ctx, placement.AdmitRequest{
		TenantID: build.TenantID, ProjectID: build.ProjectID, Environment: build.Environment,
		Demand: placement.Demand(demand), Reason: placement.RefusalDeploy,
	})
	var refusal *placement.CapacityError
	switch {
	case err == nil:
		return "", ""
	case errors.As(err, &refusal):
		r.logger.Warn("reconcile loop: the tenant's cell cannot reach the release", "build_id", build.ID, "error", err)
		return events.FailureCellCapacity, refusal.Problem().Message
	default:
		r.logger.Error("reconcile loop: capacity admission failed", "build_id", build.ID, "error", err)
		return events.FailurePlatform, "The capacity of the cell could not be checked before the release. Retry the deploy."
	}
}

// WithPlanLookup attaches the TenantPlanLookup the render paths read the
// tenant's plan from. Production wires store.PlanLimitsStore on the
// background pool (backgroundloops). The plan picks the canary steps and the
// pods' PriorityClass (#682).
func (r *BuildReconcileLoop) WithPlanLookup(lookup TenantPlanLookup) {
	r.planLookup = lookup
}

// DeliveredReleases answers whether a delivery operation names a release: the release of a
// deploy that went through the delivery outbox (store.PostgresDeliveryOutbox).
type DeliveredReleases interface {
	ReleaseHasDeliveryOperation(ctx context.Context, tenantID, releaseID string) (bool, error)
}

// DeliveryRegistrations tells whether an environment is registered for its cell's operator
// (release.DeliveryRouter).
type DeliveryRegistrations interface {
	Registered(ctx context.Context, tenantID, projectID, environment string) (bool, error)
}

// WithDeliveredReleases sets where the loop reads whether a READY release was delivered
// through the outbox.
func (r *BuildReconcileLoop) WithDeliveredReleases(delivered DeliveredReleases) {
	r.deliveredReleases = delivered
}

// DeliveredReleases is where the loop reads whether a READY release was delivered through
// the outbox; nil when the loop delivers only through GitOps.
func (r *BuildReconcileLoop) DeliveredReleases() DeliveredReleases {
	return r.deliveredReleases
}

// resolvePlan is manifests.ResolveTenantPlan over the loop's lookup. A failed
// lookup is an error: the build fails rather than deploy the app at the
// starter priority, or with a body cap the next render would change.
func (r *BuildReconcileLoop) resolvePlan(ctx context.Context, tenantID string) (manifests.TenantPlan, error) {
	var plans manifests.TenantPlanSource
	if r.planLookup != nil {
		plans = r.planLookup
	}
	return manifests.ResolveTenantPlan(ctx, plans, tenantID)
}

// Start runs the reconcile loop until the context is cancelled.
// It runs one cycle immediately on start (catching up on missed workflows from
// API downtime) and then polls at the configured interval.
func (r *BuildReconcileLoop) Start(ctx context.Context) {
	r.logger.Info("build reconcile loop started",
		"interval", r.cfg.Interval,
		"registry_url", r.cfg.RegistryURL,
		"base_domain", r.cfg.BaseDomain)

	// Immediate reconciliation on boot (replaces StartupReconciler)
	r.reconcile(ctx)

	ticker := time.NewTicker(r.cfg.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			r.logger.Info("build reconcile loop stopped")
			return
		case <-ticker.C:
			r.reconcile(ctx)
		}
	}
}

// IsProcessing returns true if the reconcile loop is currently processing a build.
// Used by BuildReaper to avoid competing on the same build (MOD-6).
func (r *BuildReconcileLoop) IsProcessing(buildID string) bool {
	_, ok := r.active.Load(buildID)
	return ok
}

// finalizer takes the loop's builds to a terminal phase.
func (r *BuildReconcileLoop) finalizer() buildFinalizer {
	return buildFinalizer{builds: r.buildStore, locker: r.locker, sse: r.eventStore,
		deployEvents: r.deployEventStore, logger: r.logger}
}
