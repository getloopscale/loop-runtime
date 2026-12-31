// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"github.com/getloopscale/loop-runtime/pkg/naming"

	"github.com/getloopscale/loop-runtime/api/internal/scaling"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// SyncClient abstracts ArgoCD sync operations (DIP).
//
// Sprint B T1.1 (plan 2026-06-01-p2-interface-contracts-robustness, ADR D1):
// interface widened from 2 to 6 methods. The 4 added methods were previously
// invoked via duck-typed assertions in release_convergence_loop.go
// (`r.sync_.(forceReconciler)` etc.). The L22 incident (commit 098b6846)
// proved that duck typing silently fails when an outer wrapper omits the
// delegation — assertion returns ok=false at runtime, becomes a no-op,
// undetected at compile time. Declaring the methods on the interface
// forces every wrapper (e.g. CircuitBreakerSyncClient) to satisfy the
// full surface OR fail to compile.
//

// ProjectEnsurer guarantees a project exists in the projects table.
// Used by the deploy flow so that deleted-then-redeployed projects
// reappear in `loopscale project list`.
type ProjectEnsurer interface {
	EnsureProject(ctx context.Context, tx db.DBTX, tenantID, name, createdBy string) error
}

// PlanCapChecker is the minimal contract the orchestrator needs to enforce
// per-service replica caps (B15, CHG-2026-04-23-B15 / MEET-2026-04-23-059).
// A nil checker means enforcement is disabled (dev / legacy callsites).
//
// CheckReplicasValue returns (allowed, planName, cap) for the given tenant
// and requested replica count. Callers map (allowed=false, plan, cap) into
// ErrReplicasExceedPlan with full context for the user. A non-nil error means
// the cap could not be verified; the submission is refused with it.
type PlanCapChecker interface {
	CheckReplicasValue(ctx context.Context, tenantID string, requested int) (allowed bool, plan string, limit int, err error)
}

// SignedImageFinder returns, per app name, the signed image an earlier build
// of the same tenant, project and commit already pushed. Apps without one are
// absent from the map. tx is the environment-lock transaction of the submit, or
// nil for a read outside the lock.
type SignedImageFinder interface {
	FindSignedImages(ctx context.Context, tx db.DBTX, tenantID, projectID, commitSHA, sourceDigest string) (map[string]db.ReusedImage, error)
}

// ImageRegistry returns the images of images, keyed by app name, that the
// tenant registry still holds. It is a network call: SubmitBuild makes it before
// it takes the environment lock (#820).
type ImageRegistry interface {
	HeldImages(ctx context.Context, tenantID string, images map[string]db.ReusedImage) (map[string]db.ReusedImage, error)
}

// ProjectDeletions says whether a project, or one of its environments, is being deleted.
type ProjectDeletions interface {
	ProjectBeingDeleted(ctx context.Context, tenantID, project, environment string) (bool, error)
}

// BuildOrchestratorDeps holds all dependencies for BuildOrchestrator.
type BuildOrchestratorDeps struct {
	// Deletions refuses a deploy to a project or environment being deleted (#1011). Nil
	// checks nothing.
	Deletions      ProjectDeletions
	BuildStore     db.BuildStore
	ReleaseStore   db.ReleaseStore
	EnvTargetStore store.EnvironmentTargetStore
	ProjectStore   ProjectEnsurer // nil = project ensure disabled (local dev without projects table)
	EventStore     interface {
		Append(ctx context.Context, buildID string, eventType string, data json.RawMessage) (int64, error)
	}
	Workflow deploycontracts.WorkflowSubmitter
	Sync     deploycontracts.SyncClient
	Locker   deploycontracts.EnvironmentLocker
	GitOps   deploycontracts.GitOpsPusher
	// Delivery activates a completed build. Required: it is constructed once at
	// the composition root and shared with the rollback orchestrator, so both
	// write through the same outbox and read manifests with the same reader.
	Delivery          deploycontracts.DeliveryActivator
	RegistryURL       string        // Container registry URL for BuildPlan image tag resolution
	ArgocdSyncTimeout time.Duration // 0 = default 120s
	// B15: plan-cap enforcement for per-service replica count. nil = disabled.
	PlanCap PlanCapChecker
	// KEDAEnabled gates scale-to-zero (MinReplicas=0). When false, min:0 is rejected.
	KEDAEnabled bool
	// ProgressiveDelivery is Config.ProgressiveDelivery, the mode the release renders in: it
	// decides which autoscaled apps get a ScaledObject, whose name the deploy checks. False
	// checks every autoscaled app, the stricter answer.
	ProgressiveDelivery bool
	// B40: ScalingResolver merges yaml AppSpecs with persisted scaling config
	// (app_scaling_config). When non-nil, Submit calls Resolve before
	// enforceScaling + BuildAppSpec persistence so DB rows take precedence
	// (D1) and plan caps operate on resolved config (MEET-2026-04-23-059
	// Constraint 6). Nil = disabled (yaml-only — backward-compat).
	ScalingResolver scaling.ScalingResolver
	// AuditLogger persists supply-chain audit events. When non-nil and
	// the build callback reports SUCCEEDED, the orchestrator emits one
	// `image.signed` audit entry per app with a cosign signature
	// (T1.2 mitigation #3 of MEET-2026-05-12). Nil-safe.
	AuditLogger ports.AuditLogger
	// DeployTimelineSpawn is the canonical hook for spawning the
	// per-deploy 5-phase aggregator goroutine when a build transitions
	// to RUNNING. The wired function constructs the sink + source
	// readers + calls aggregator.SpawnFor.
	//
	// Plan deploy-timeline-canonical-5-phases T5.1 — keeps the
	// orchestrator decoupled from adapter wiring (sponsor T2 boundary).
	// Nil-safe: when nil, no aggregator spawns and SubmitBuild returns
	// identically (backwards-compat).
	DeployTimelineSpawn DeployTimelineSpawner
	// J-16 slice 3 (MEET-2026-07-04-001): deploy.failed outbox writer for the
	// build-completed FAILED path. May be nil (emit skipped).
	DeployEventStore store.DeployEventStore
	// SignedImages finds the images earlier builds of the same commit and
	// source archive already built and signed, so SubmitBuild reuses them by
	// digest instead of building them again. Nil disables reuse: every app is
	// built, each under a tag of its own build.
	SignedImages SignedImageFinder
	// ImageRegistry leaves out of the reuse every signed image the tenant
	// registry no longer holds, whose app is then built again. Nil takes every
	// recorded image as held.
	ImageRegistry ImageRegistry
	// Sources resolves the source reference of a submission (the commit of a
	// push or preview, the id of an upload) to the archive the build downloads.
	// Required: a submission whose reference has no archive is refused.
	Sources sourcearchive.Registry
	// BuildRegistry creates the repositories a build pushes to and mints the
	// build's push credential, both under its tenant's identity. Required: an
	// orchestrator without it refuses every submission.
	BuildRegistry BuildRegistry
}

// BuildRegistry prepares the registry for one build of a tenant.
type BuildRegistry interface {
	// EnsureRepository creates, when missing, the repository of tenant's app under
	// projectRef, and refuses one another tenant or project owns.
	EnsureRepository(ctx context.Context, tenant string, projectRef naming.ProjectRef, app string) error
	// PushCredential returns the BuildKit registry config (a Docker config.json)
	// holding a credential of tenant that lasts through one build.
	PushCredential(ctx context.Context, tenant string) ([]byte, error)
}

// DeployTimelineSpawner is the canonical callback the orchestrator
// invokes after build.started is emitted. Implementations construct
// the EventSink + N SourceReaders and call aggregator.SpawnFor.
type DeployTimelineSpawner func(ctx context.Context, deployID string)

// BuildOrchestrator orchestrates the entire deploy flow:
// build submission, completion callback, release creation, and activation.
//
// Build lifecycle methods are split across files:
//   - build_orchestrator.go: constructor, types, interfaces, FindReleaseForBuild
//   - build_orchestrator_submit.go: SubmitBuild, failQueuedBuild
//   - build_orchestrator_cancel.go: CancelBuild
//   - build_orchestrator_complete.go: OnBuildCompleted
//   - build_orchestrator_retry.go: RetryReleaseActivation
//
// Release activation methods live in release_activator.go.
type BuildOrchestrator struct {
	deletions      ProjectDeletions
	buildStore     db.BuildStore
	releaseStore   db.ReleaseStore
	envTargetStore store.EnvironmentTargetStore
	projectStore   ProjectEnsurer
	eventStore     interface {
		Append(ctx context.Context, buildID string, eventType string, data json.RawMessage) (int64, error)
	}
	workflow            deploycontracts.WorkflowSubmitter
	sync                deploycontracts.SyncClient
	locker              deploycontracts.EnvironmentLocker
	gitops              deploycontracts.GitOpsPusher
	delivery            deploycontracts.DeliveryActivator // MEET-009: polymorphic release activation
	registryURL         string                            // Container registry URL for BuildPlan image tag resolution
	argocdSyncTimeout   time.Duration
	planCap             PlanCapChecker          // B15: nil = enforcement disabled
	kedaEnabled         bool                    // gates scale-to-zero (min=0)
	progressiveDelivery bool                    // the render mode the ScaledObject name check follows
	scalingResolver     scaling.ScalingResolver // B40: nil = yaml-only (backward-compat)
	auditLogger         ports.AuditLogger       // T1.2 mitigation #3: per-sign cosign audit
	deployTimelineSpawn DeployTimelineSpawner   // plan T5.1 — nil-safe
	// J-16 slice 3 (MEET-2026-07-04-001): stages deploy.failed on the outbox
	// when the build workflow reports FAILED. Nil-safe (emit skipped).
	deployEventStore store.DeployEventStore
	// deliveredReleases tells a release a delivery operation names (deliveredDespiteConflict).
	// It is the Delivery itself when that reads it (release.DeliveryRouter), so a binary
	// that delivers through the outbox has it with nothing more to wire.
	deliveredReleases DeliveredReleases
	// registrations tells an environment its cell's operator delivers, whose apps cannot
	// scale to zero yet (refuseScaleToZeroOnOperatorCell). It is the Delivery itself when
	// that reads it, as deliveredReleases is.
	registrations DeliveryRegistrations
	signedImages  SignedImageFinder // nil = every app is built
	imageRegistry ImageRegistry     // nil = every recorded image is held
	sources       sourcearchive.Registry
	buildRegistry BuildRegistry
}

// defaultArgocdSyncTimeout is used when no timeout is configured.
// 600s accommodates monorepo deploys with multiple apps (3+ Deployments rolling
// out simultaneously, each with image pull + rollout + cert issuance + health probes).
// At 300s, 3-app monorepos consistently hit SYNC_FAILED during ArgoCD WaitForSync.
const defaultArgocdSyncTimeout = 600 * time.Second

// NewBuildOrchestrator creates a new BuildOrchestrator with all dependencies injected.
func NewBuildOrchestrator(deps BuildOrchestratorDeps) *BuildOrchestrator {
	syncTimeout := deps.ArgocdSyncTimeout
	if syncTimeout == 0 {
		syncTimeout = defaultArgocdSyncTimeout
	}
	// config.Validate guarantees a registry: the k3d default exists only in development.
	registryURL := deps.RegistryURL
	delivered, _ := deps.Delivery.(DeliveredReleases)
	registrations, _ := deps.Delivery.(DeliveryRegistrations)
	return &BuildOrchestrator{
		deletions:           deps.Deletions,
		buildStore:          deps.BuildStore,
		releaseStore:        deps.ReleaseStore,
		envTargetStore:      deps.EnvTargetStore,
		projectStore:        deps.ProjectStore,
		eventStore:          deps.EventStore,
		workflow:            deps.Workflow,
		sync:                deps.Sync,
		locker:              deps.Locker,
		gitops:              deps.GitOps,
		delivery:            deps.Delivery,
		registryURL:         registryURL,
		argocdSyncTimeout:   syncTimeout,
		planCap:             deps.PlanCap, // B15: optional plan-cap enforcement
		kedaEnabled:         deps.KEDAEnabled,
		progressiveDelivery: deps.ProgressiveDelivery,
		scalingResolver:     deps.ScalingResolver,     // B40: nil-safe (resolveScaling handles)
		auditLogger:         deps.AuditLogger,         // T1.2 mitigation #3: nil = no-op
		deployTimelineSpawn: deps.DeployTimelineSpawn, // plan T5.1: nil = no-op
		deployEventStore:    deps.DeployEventStore,    // J-16 slice 3: nil = no emit
		deliveredReleases:   delivered,
		registrations:       registrations,
		signedImages:        deps.SignedImages,
		imageRegistry:       deps.ImageRegistry,
		sources:             deps.Sources,
		buildRegistry:       deps.BuildRegistry,
	}
}

// resolveScaling delegates to scalingResolver when wired; otherwise returns
// apps unchanged. This nil-safe accessor keeps existing tests working without
// requiring the resolver to be set (backward-compat per T1.2 Deep Dives).
//
// Per D1: when DB row exists, it overrides yaml; when absent, yaml preserved.
// Race condition (T2.1 Deep Dive): resolve runs inside the submit transaction.
// A concurrent `loopscale scale` Upsert running between resolve start and tx commit
// produces a stale BuildAppSpec snapshot — acceptable per eventual consistency
// (next deploy picks up the newer state). The serializable isolation level
// guarantees no torn reads within this transaction.
func (o *BuildOrchestrator) resolveScaling(
	ctx context.Context,
	tenantID, projectID, environment string,
	apps []deploycontracts.AppSpec,
) ([]deploycontracts.AppSpec, error) {
	if o.scalingResolver == nil {
		return apps, nil
	}
	return o.scalingResolver.Resolve(ctx, tenantID, projectID, environment, apps)
}

// FindReleaseForBuild returns the most recent release for a build, or nil if none exists.
// Used by the reconcile loop to determine whether Activate() has already been called.
func (o *BuildOrchestrator) FindReleaseForBuild(ctx context.Context, buildID string) (*db.Release, error) {
	return o.releaseStore.GetLatestByBuildID(ctx, buildID)
}

// errDeliveryNotWired is returned when a build reaches activation on an
// orchestrator constructed without a DeliveryActivator — a wiring bug that must
// fail the activation loudly rather than panic on a nil interface.
var errDeliveryNotWired = &loopruntimeerrors.LoopRuntimeError{
	Code:    loopruntimeerrors.ErrInternalError.Code,
	Message: "build orchestrator: no delivery activator wired; set BuildOrchestratorDeps.Delivery at the composition root",
}

// activate hands a completed build to the wired delivery activator.
func (o *BuildOrchestrator) activate(ctx context.Context, build *db.Build, result deploycontracts.BuildCallbackRequest) error {
	if o.delivery == nil {
		return errDeliveryNotWired
	}
	return o.delivery.Activate(ctx, activationBuildFrom(build), result)
}

// finalizer takes the orchestrator's builds to a terminal phase.
func (o *BuildOrchestrator) finalizer() buildFinalizer {
	return buildFinalizer{builds: o.buildStore, locker: o.locker, sse: o.eventStore,
		deployEvents: o.deployEventStore, logger: slog.Default()}
}
