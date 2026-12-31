// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"errors"
	"fmt"
	"github.com/getloopscale/loop-runtime/pkg/naming"
	"log/slog"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/events"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/scaling"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
	"github.com/getloopscale/loop-runtime/pkg/enforcement"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// SubmitBuild acquires the environment lock to reserve a build slot, then
// submits the workflow OUTSIDE the lock to avoid holding it during slow
// Argo API calls (REVIEW-BLOCKER-1 fix).
//
// Steps (spec SS10.1, steps 4-11):
//  1. Acquire environment lock
//  2. Check concurrent build (HasActiveBuild) -- INSIDE the lock
//  3. Create Build record (QUEUED) + persist apps spec -- INSIDE the lock
//  4. Release lock (transaction commits) -- build exists as QUEUED
//  5. Submit Argo Workflow (OUTSIDE the lock)
//  6. Persist workflow ID, transition QUEUED -> RUNNING, emit SSE
//
// If workflow submission fails (step 5), the build is immediately transitioned
// to FAILED so the environment is unblocked. The build reaper also covers this
// case (5min QUEUED timeout) as a safety net.
//
// Returns ErrDeployInProgress if another build is active.
// Returns ErrLockTimeout if the lock cannot be acquired within 5s.
func (o *BuildOrchestrator) SubmitBuild(ctx context.Context, req deploycontracts.SubmitBuildRequest) (*deploycontracts.SubmitBuildResponse, error) {
	// MEET-2026-03-30-020: distributed tracing (C3 naming convention)
	ctx, span := otel.Tracer("loop-runtime-api").Start(ctx, "loop-runtime.api.build.submit",
		trace.WithAttributes(
			attribute.String("loop-runtime.tenant", req.TenantID),
			attribute.String("loop-runtime.project", req.ProjectID),
			attribute.String("loop-runtime.environment", req.Environment),
		))
	defer span.End()

	if o.buildRegistry == nil {
		return nil, errors.New("builds: the orchestrator has no build registry: it cannot create a build's repositories or mint its push credential")
	}

	// The reference is resolved before anything is reserved, so one with no
	// archive is refused with no build row behind it. The build row records the
	// archive it resolves to; the archive the build downloads is the one the
	// reference resolves to again once the row is committed (below), and it must
	// be the same bytes.
	expected, err := o.resolveSource(ctx, req.TenantID, req.CommitSHA)
	if err != nil {
		return nil, err
	}
	// A redeploy names the archive of the build it repeats, and a GitHub push or
	// preview names the archive it packed: a reference that resolves to other
	// bytes no longer holds that source.
	if req.SourceDigest != "" && !sameArchive(expected, req.SourceDigest, req.SourceSize) {
		return nil, loopruntimeerrors.ErrSourceNotFound
	}

	// The images an earlier build of this commit signed, and that the tenant
	// registry still holds. Asking the registry is a network call, so it runs
	// here, before the environment lock; under the lock the database is read
	// again and only an image found both times is reused (#820).
	heldImages, err := o.heldSignedImages(ctx, req, expected.Digest)
	if err != nil {
		return nil, err
	}

	// Phase 1 (INSIDE lock): reserve build slot as QUEUED
	var buildID string
	var projectRef naming.ProjectRef
	// reusedImages holds, per app, the signed image an earlier build of this
	// commit already pushed; those apps are not rebuilt.
	var reusedImages map[string]db.ReusedImage

	err = o.locker.WithLock(ctx, req.TenantID, req.ProjectID, req.Environment, func(tx db.DBTX) error {
		// Step 1: a build that started after a deletion stopped the deploys would put back
		// what the deletion removes (#1011). Inside the lock, which the deletion also takes.
		if o.deletions != nil {
			deleting, err := o.deletions.ProjectBeingDeleted(ctx, req.TenantID, req.ProjectID, req.Environment)
			if err != nil {
				return wrapSubmitBuildError(StageCheckActiveBuilds, err)
			}
			if deleting {
				return loopruntimeerrors.ErrProjectBeingDeleted
			}
		}

		// Step 2: concurrent build check INSIDE the lock (Rule 6)
		hasActive, err := o.buildStore.HasActiveBuild(ctx, tx, req.TenantID, req.ProjectID, req.Environment)
		if err != nil {
			return wrapSubmitBuildError(StageCheckActiveBuilds, err)
		}
		if hasActive {
			return loopruntimeerrors.ErrDeployInProgress
		}

		// Step 2.2: B40 — resolve scaling from app_scaling_config DB rows BEFORE
		// plan-cap enforcement. Per D1 (DB > loopzero.yaml when row exists), this
		// closes the hole MEET-2026-04-23-059 Constraint 6 — plan caps must
		// operate on the config that becomes K8s state, not on user-supplied
		// yaml. Resolve runs inside the tx scope (serializable isolation
		// guarantees no torn reads). Race condition with concurrent scale
		// upsert is acceptable per eventual consistency (T2.1 Deep Dives).
		resolvedApps, err := o.resolveScaling(ctx, req.TenantID, req.ProjectID, req.Environment, req.Apps)
		if err != nil {
			return wrapSubmitBuildError(StageResolveScaling, err)
		}
		req.Apps = resolvedApps

		// Step 2.3: B15 scaling validation + plan-cap enforcement.
		// This is the authoritative gate covering BOTH the CLI deploy path and
		// the GitHub App auto-deploy path — bypass here means a plan-cap
		// enforcement hole (MEET-2026-04-23-059 Constraint 6). Operates on
		// resolved AppSpec per B40 fix above.
		//
		// Sprint 6 /review CODE-003 LOW: enforceScaling returns a *LoopRuntimeError
		// directly (ErrScalingAmbiguous / ErrReplicasExceedPlan / etc.) by
		// design — bypassing wrapSubmitBuildError so mapBuildError dispatches
		// it via the *LoopRuntimeError ladder branch with its own code, not as
		// SubmitBuildError. The wrap helper EC-3 guard also short-circuits
		// any *LoopRuntimeError that reaches it (defense-in-depth).
		if err := checkRunApps(req.Apps); err != nil {
			return err
		}
		if err := enforceScaling(ctx, req.ProjectID, req.Apps, o.planCap, req.TenantID, o.kedaEnabled, o.progressiveDelivery); err != nil {
			return err
		}
		if err := o.refuseScaleToZeroOnOperatorCell(ctx, req); err != nil {
			return err
		}
		// #1428: refuse a project and app whose names together make a rendered name
		// Kubernetes cannot hold, before anything is stored, not at render time.
		if err := checkAppObjectNames(req.ProjectID, req.Apps, o.progressiveDelivery); err != nil {
			return err
		}

		// Step 2.6: find the images earlier builds of this commit and source
		// archive already built and signed; the build reuses them by digest. An
		// app with none is built again under a tag of this build
		// (naming.BuildImageTag), which no earlier image holds. Database only:
		// the registry answer comes from before the lock.
		reusedImages, err = o.findSignedImages(ctx, tx, req, expected.Digest, heldImages)
		if err != nil {
			return wrapSubmitBuildError(StageFindSignedImages, err)
		}

		// Step 2.7: ensure project exists in projects table (idempotent).
		// After `loopscale project delete` + redeploy, the build succeeds but the
		// project doesn't appear in `loopscale project list` because it was hard-deleted.
		//
		// After every check on purpose: adding a NEW project takes the account's
		// advisory lock until this transaction commits, so every other deploy of
		// the account that adds a project waits for it. Only the build insert and
		// its app specs, both writes of this transaction, run after it, and the
		// registry check runs before the lock (#820, #1424). The insert comes after
		// it because it takes builds.project_ref from this row, and that id names
		// the repositories the build pushes to.
		if o.projectStore != nil {
			ensureCtx, ensureSpan := otel.Tracer("loop-runtime-api").Start(ctx, "loop-runtime.api.project.ensure",
				trace.WithAttributes(
					attribute.String("loop-runtime.tenant", req.TenantID),
					attribute.String("loop-runtime.project", req.ProjectID),
				))
			if err := o.projectStore.EnsureProject(ensureCtx, tx, req.TenantID, req.ProjectID, req.CreatedBy); err != nil {
				ensureSpan.RecordError(err)
				ensureSpan.SetStatus(codes.Error, err.Error())
				ensureSpan.End()
				return wrapSubmitBuildError(StageEnsureProject, err)
			}
			ensureSpan.End()
		}

		// Step 3: create Build (QUEUED)
		build := &db.Build{
			TenantID:      req.TenantID,
			ProjectID:     req.ProjectID,
			Environment:   req.Environment,
			CommitSHA:     req.CommitSHA,
			CreatedBy:     req.CreatedBy,
			CorrelationID: req.CorrelationID,
			SourceDigest:  expected.Digest,
			SourceSize:    expected.Size,
		}
		if err := o.buildStore.Create(ctx, tx, build); err != nil {
			return wrapSubmitBuildError(StageCreateBuild, err)
		}
		buildID = build.ID
		projectRef = naming.ProjectRef(build.ProjectRef)

		// C-01 fix: Persist app specs so the reconcile loop can generate
		// manifests and compute image references when the workflow completes.
		var appsSpec []db.BuildAppSpec
		for _, a := range req.Apps {
			spec := db.BuildAppSpec{
				Name:      a.Name,
				Type:      a.Type,
				Rendering: a.Rendering,
				Port:      a.Port,
				Start:     a.Start,   // T0.2: persist declared start (canonical Dockerfile CMD)
				Path:      a.Path,    // T0.2: persist app path (monorepo target)
				Build:     a.Build,   // T0.2: persist build mode
				Runtime:   a.Runtime, // T0.1 (F-dom-2 wiring): persist services.json runtime
				// #404: the probe path every render of this build's release uses.
				HealthPath:     a.HealthPath,
				Secrets:        a.Secrets,
				Replicas:       a.Replicas,
				TimeoutSeconds: a.TimeoutSeconds,
			}
			if img, ok := reusedImages[a.Name]; ok {
				spec.ReusedImage = &img
			}
			if a.Autoscaling != nil {
				spec.Autoscaling = &db.BuildAppAutoscaling{
					MinReplicas:  a.Autoscaling.MinReplicas,
					MaxReplicas:  a.Autoscaling.MaxReplicas,
					TargetCPU:    a.Autoscaling.TargetCPU,
					TargetMemory: a.Autoscaling.TargetMemory,
				}
			}
			appsSpec = append(appsSpec, spec)
		}
		if err := o.buildStore.SetAppsSpec(ctx, tx, build.ID, appsSpec); err != nil {
			return wrapSubmitBuildError(StageSetAppsSpec, err)
		}

		return nil
	})

	if err != nil {
		return nil, err
	}

	// The committed build row now names the reference and its archive, and the
	// collector keeps the archive a build names, checked under the archive's
	// lock. Resolving again under that lock, after the commit and outside the
	// environment lock, settles the order without a time window: either the
	// collector ran first and the reference no longer resolves, or resolves to
	// another archive published since, so the build fails here; or this
	// resolution ran first and the collector, which comes after it, sees the
	// build. Between the first resolution and the build row only the grace
	// window of unused archives stood in the way.
	source, err := o.resolveSource(ctx, req.TenantID, req.CommitSHA)
	if err == nil && !sameArchive(source, expected.Digest, expected.Size) {
		err = loopruntimeerrors.ErrSourceChanged
	}
	if err != nil {
		if code := sourceFailureCode(err); code == events.FailureSourceUnavailable {
			o.failQueuedBuild(ctx, buildID, req.TenantID, code, fmt.Sprintf("the source %s changed or was collected before the build was recorded: %v", req.CommitSHA, err))
		} else {
			o.failQueuedBuild(ctx, buildID, req.TenantID, code, fmt.Sprintf("the source %s could not be read again before the build was recorded. Retry the deploy.", req.CommitSHA))
		}
		return nil, err
	}
	// The build waited QUEUED while its source resolved again, which waits for
	// a collector holding the archive's lock; the reaper or a cancellation may
	// have ended it meanwhile. A build this submission no longer owns starts no
	// workflow.
	if err := o.requireStillQueued(ctx, buildID, req.TenantID); err != nil {
		return nil, err
	}

	// Phase 2 (OUTSIDE lock): submit workflow and activate build.
	// Lock is released -- Argo API latency no longer blocks other deploys.
	// If anything below fails, the build stays QUEUED briefly, then we
	// immediately transition it to FAILED so the env is unblocked.

	// Normalize AppSpecs into AppUnits and create a BuildPlan.
	// The BuildPlan resolves all paths, image tags, and strategies before
	// reaching the WorkflowBuilder -- no inference happens in the pipeline.
	var units []deploycontracts.AppUnit
	for _, a := range req.Apps {
		unit, normErr := deploycontracts.NormalizeApp(a.Name, a)
		if normErr != nil {
			// BRC-001 fix: fail the QUEUED build immediately so the environment
			// is unblocked. Previously, the build sat QUEUED until the reaper
			// fired (5min timeout), blocking all deploys to this environment.
			o.failQueuedBuild(ctx, buildID, req.TenantID, events.FailureAppSpecInvalid, fmt.Sprintf("app normalization failed: %v", normErr))
			return nil, wrapSubmitBuildError(StageNormalizeApp, fmt.Errorf("normalize app %q: %w", a.Name, normErr))
		}
		units = append(units, unit)
	}
	// The build pushes to the repositories of the project row it was recorded
	// under, named by that row's id; config.Validate guarantees the registry URL.
	registry, err := naming.ParseTenantRegistry(o.registryURL)
	if err != nil {
		o.failQueuedBuild(ctx, buildID, req.TenantID, events.FailureBuildSubmit, fmt.Sprintf("tenant registry: %v", err))
		return nil, wrapSubmitBuildError(StageNormalizeApp, err)
	}
	plan, err := deploycontracts.CreateBuildPlan(units, registry, req.TenantID, projectRef, req.CommitSHA, buildID)
	if err != nil {
		o.failQueuedBuild(ctx, buildID, req.TenantID, events.FailureBuildSubmit, fmt.Sprintf("build plan: %v", err))
		return nil, wrapSubmitBuildError(StageNormalizeApp, err)
	}
	for i := range plan.Apps {
		if img, ok := reusedImages[plan.Apps[i].AppName]; ok {
			plan.Apps[i].ReusedDigest = img.Digest
		}
	}

	registryConfig, err := o.prepareRegistry(ctx, req.TenantID, projectRef, plan)
	if err != nil {
		o.failQueuedBuild(ctx, buildID, req.TenantID, events.FailureBuildSubmit, fmt.Sprintf("registry: %v", err))
		return nil, wrapSubmitBuildError(StagePrepareRegistry, err)
	}

	wfSpec := deploycontracts.WorkflowSpec{
		BuildID:        buildID,
		TenantID:       req.TenantID,
		ProjectID:      req.ProjectID,
		Environment:    req.Environment,
		CommitSHA:      req.CommitSHA,
		SourceDigest:   source.Digest,
		SourceSize:     source.Size,
		SourceObjectID: source.ObjectID,
		NoCache:        req.NoCache,
		Apps:           req.Apps,
		Plan:           &plan,
		CorrelationID:  req.CorrelationID,
		Namespace:      "argo",
		RegistryConfig: registryConfig,
	}
	workflowID, submitErr := o.workflow.Submit(ctx, wfSpec)
	if submitErr != nil {
		// Workflow submit failed -- immediately fail the build so the environment
		// is unblocked. The build reaper is a safety net (5min QUEUED timeout)
		// but immediate failure gives better UX.
		o.failQueuedBuild(ctx, buildID, req.TenantID, events.FailureBuildSubmit, fmt.Sprintf("Workflow submission failed: %v", submitErr))
		return nil, wrapSubmitBuildError(StageSubmitWorkflow, submitErr)
	}

	// Persist workflow ID (outside lock, tx=nil -> uses pool directly)
	if err := o.buildStore.SetWorkflowID(ctx, nil, buildID, workflowID); err != nil {
		slog.Error("submit build: failed to set workflow ID after submit",
			"build_id", buildID, "workflow_id", workflowID, "error", err)
		// Non-fatal: reconcile loop will find the workflow by label matching.
		// The build will still work, just cancel won't correlate by workflow ID.
	}

	// Transition QUEUED -> RUNNING. Runs OUTSIDE the advisory lock, so use the
	// lock-free CAS variant (M9 5b, ADR 2026-07-03-m9-5b-nil-tx-status-atomicity):
	// a single conditional UPDATE (WHERE status=QUEUED) instead of a nil-tx
	// read-modify-write that could split fetch+update across two pooled
	// connections and clobber a concurrent lock-holder's terminal write.
	started := false
	if b, err := o.buildStore.UpdateStatusIfCurrent(ctx, buildID, req.TenantID, statemachine.BPhQueued, string(statemachine.BPEventStarted)); err != nil {
		slog.Error("submit build: failed to transition to RUNNING",
			"build_id", buildID, "error", err)
		// Non-fatal: reconcile loop handles EC-N (QUEUED build with completed workflow).
	} else if b == nil {
		// Superseded: a concurrent lock-holder (reaper / reconcile / callback)
		// already advanced the build past QUEUED. The reconcile backstop owns it.
		slog.Debug("submit build: build advanced past QUEUED before RUNNING flip — reconcile backstop owns it",
			"build_id", buildID)
	} else {
		started = true
	}

	// Emit SSE build.started -- include app names for CLI per-app rendering
	// (F-01) -- only when this submission moved the build to RUNNING: a build
	// another actor ended never ran.
	if started {
		appNames := make([]string, len(req.Apps))
		for i, a := range req.Apps {
			appNames[i] = a.Name
		}
		eventData := events.SafeJSONMarshal(map[string]interface{}{
			"build_id": buildID,
			"status":   "running",
			"apps":     appNames,
		})
		if _, err := o.eventStore.Append(ctx, buildID, "build.started", eventData); err != nil {
			slog.Error("submit build: failed to emit SSE event",
				"build_id", buildID, "error", err)
		}
	}

	// Plan deploy-timeline-canonical-5-phases T5.1 — spawn the per-deploy
	// 5-phase aggregator goroutine. Nil-safe: when no spawner is wired
	// (legacy / test configurations), submit behavior is identical to
	// before.
	//
	// LIVE-caught 2026-06-18: pass context.Background(), NOT the HTTP
	// request ctx. SubmitBuild returns 202 immediately; the request
	// handler completes and its ctx is canceled — the goroutine would
	// see ctx.Done() and exit before emitting any deploy_timeline.*
	// event. The aggregator owns its own lifecycle and exits via FSM
	// terminal-state OR explicit cancel from outside.
	if o.deployTimelineSpawn != nil {
		o.deployTimelineSpawn(context.Background(), buildID)
	}

	metrics.BuildQueueDepth.Inc()

	span.SetAttributes(attribute.String("loop-runtime.build_id", buildID))

	streamURL := fmt.Sprintf("/api/v1/builds/%s/stream", buildID)
	return &deploycontracts.SubmitBuildResponse{
		BuildID:   buildID,
		StreamURL: streamURL,
	}, nil
}

// heldSignedImages returns, outside any lock, the signed images earlier builds
// of the request's commit pushed that the tenant registry still holds, keyed by
// app name. It returns none when no registry is wired: findSignedImages then
// takes every recorded image as held.
func (o *BuildOrchestrator) heldSignedImages(ctx context.Context, req deploycontracts.SubmitBuildRequest, sourceDigest string) (map[string]db.ReusedImage, error) {
	if o.signedImages == nil || o.imageRegistry == nil || req.CommitSHA == "" {
		return nil, nil
	}
	// Outside the lock no transaction sets the tenant for Row Level Security:
	// the read relies on the tenant scope of ctx, which resolveSource, also
	// outside the lock, already needs.
	recorded, err := o.signedImages.FindSignedImages(ctx, nil, req.TenantID, req.ProjectID, req.CommitSHA, sourceDigest)
	if err != nil {
		return nil, wrapSubmitBuildError(StageFindSignedImages, fmt.Errorf("find signed images of commit %s: %w", req.CommitSHA, err))
	}
	if len(recorded) == 0 {
		return nil, nil
	}
	held, err := o.imageRegistry.HeldImages(ctx, req.TenantID, recorded)
	if err != nil {
		return nil, wrapSubmitBuildError(StageCheckImageRegistry, fmt.Errorf("check the signed images of commit %s in the tenant registry: %w", req.CommitSHA, err))
	}
	return held, nil
}

// findSignedImages returns the signed images earlier builds of the request's
// commit pushed, keyed by app name, read on tx. With a registry wired it keeps
// only the images held reports with the same digest: one recorded after the
// registry was asked, or recorded again with another digest, is built again.
// It returns none when no finder is wired or the request names no commit.
func (o *BuildOrchestrator) findSignedImages(ctx context.Context, tx db.DBTX, req deploycontracts.SubmitBuildRequest, sourceDigest string, held map[string]db.ReusedImage) (map[string]db.ReusedImage, error) {
	if o.signedImages == nil || req.CommitSHA == "" {
		return nil, nil
	}
	images, err := o.signedImages.FindSignedImages(ctx, tx, req.TenantID, req.ProjectID, req.CommitSHA, sourceDigest)
	if err != nil {
		return nil, fmt.Errorf("find signed images of commit %s: %w", req.CommitSHA, err)
	}
	if o.imageRegistry == nil {
		return images, nil
	}
	for app, img := range images {
		if h, ok := held[app]; !ok || h.Digest != img.Digest || h.ProjectRef != img.ProjectRef {
			delete(images, app)
		}
	}
	return images, nil
}

// enforceScaling rejects requests that set both `replicas` and `autoscaling`
// (ErrScalingAmbiguous) or whose requested per-service replica count exceeds
// the tenant's plan cap (ErrReplicasExceedPlan).
//
// B15 (CHG-2026-04-23-B15 / MEET-2026-04-23-059) Constraint 6: the check MUST
// live in SubmitBuild so both CLI and GitHub App auto-deploy paths are covered.
// A nil checker disables enforcement (dev / legacy callsites).
// checkRunApps refuses, before any build exists, a run whose fields do not fit a run, and a
// request whose apps are all runs: such a release would render nothing, and no delivery
// path has the DefinitionReady state it needs yet (#1767).
func checkRunApps(apps []deploycontracts.AppSpec) error {
	runs := 0
	for _, a := range apps {
		if err := deploycontracts.CheckRunShape(a.Name, a); err != nil {
			return loopruntimeerrors.NewLoopRuntimeError("VALIDATION_FAILED", err.Error())
		}
		if a.Type == deploycontracts.AppTypeRun {
			runs++
		}
	}
	if runs > 0 && runs == len(apps) {
		return loopruntimeerrors.NewLoopRuntimeError("VALIDATION_FAILED",
			"every app of the request is a run, and a release of runs alone cannot be delivered yet (getloopscale/loop-runtime#1767); deploy them beside a server or a worker")
	}
	return nil
}

func enforceScaling(ctx context.Context, projectID string, apps []deploycontracts.AppSpec, checker PlanCapChecker, tenantID string, kedaEnabled, progressive bool) error {
	for _, a := range apps {
		hasReplicas := a.Replicas > 0
		hasAutoscaling := a.Autoscaling != nil

		if hasAutoscaling {
			as := &manifests.AutoscalingConfig{MinReplicas: a.Autoscaling.MinReplicas, MaxReplicas: a.Autoscaling.MaxReplicas}
			if err := scaling.CheckScaledObjectName(projectID, a.Name, progressive, as); err != nil {
				return err
			}
		}

		// KEDA gate: scale-to-zero (min=0) requires KEDA to be enabled on the cluster.
		if hasAutoscaling && a.Autoscaling.MinReplicas == 0 && a.Autoscaling.MaxReplicas > 0 && !kedaEnabled {
			return loopruntimeerrors.NewLoopRuntimeError(
				"SCALE_TO_ZERO_UNAVAILABLE",
				fmt.Sprintf("App '%s': scale-to-zero is not available on this cluster. Use min >= 1 for autoscaling, or contact support to enable scale-to-zero.", a.Name))
		}

		if hasReplicas && hasAutoscaling {
			// B15: observe mutual-exclusion rejections under the same metric so
			// dashboards show a single plan-enforcement signal.
			metrics.PlanLimitViolations.WithLabelValues("scaling_ambiguous", "").Inc()
			// The HTTP status is resolved by errorshttp.Status from the code.
			return loopruntimeerrors.NewLoopRuntimeError(
				loopruntimeerrors.ErrScalingAmbiguous.Code,
				fmt.Sprintf("App '%s': %s", a.Name, loopruntimeerrors.ErrScalingAmbiguous.Message))
		}
		if checker == nil {
			continue
		}
		// Determine the effective maximum replica count for cap checks.
		// autoscaling.max is the ceiling; replicas is a fixed count.
		var requested int
		switch {
		case hasAutoscaling:
			requested = a.Autoscaling.MaxReplicas
		case hasReplicas:
			requested = a.Replicas
		default:
			continue // default replicas=1, no plan cap interaction
		}
		if requested <= 0 {
			continue
		}
		allowed, plan, cap, err := checker.CheckReplicasValue(ctx, tenantID, requested)
		if err != nil {
			return err
		}
		if !allowed {
			// B15 MEET-059 action #9: emit counter so dashboards/alerts can
			// surface plan-limit friction without scraping audit logs.
			metrics.PlanLimitViolations.WithLabelValues("max_replicas_per_service", plan).Inc()
			return loopruntimeerrors.NewReplicasExceedPlan(plan, cap, requested, a.Name)
		}
		// Scale to zero needs the plan the scale request asks for (enforcement.AssertKEDAAllowed).
		if hasAutoscaling && a.Autoscaling.MinReplicas == 0 && enforcement.AssertKEDAAllowed(plan) != nil {
			return loopruntimeerrors.NewPlanUpgradeRequired("pro", plan, "KEDA scale-to-zero")
		}
	}
	return nil
}

// failQueuedBuild transitions a QUEUED build to FAILED when workflow submission
// fails. This runs OUTSIDE the advisory lock — DELIBERATELY (REVIEW-BLOCKER-1:
// immediately unblock the environment on submit failure). It uses the lock-free
// CAS variant (M9 5b, ADR 2026-07-03-m9-5b-nil-tx-status-atomicity): a single
// conditional UPDATE (WHERE status=QUEUED) that is atomic without a tx and is a
// correct no-op if a concurrent lock-holder (e.g. the reaper) already terminated
// the build. tenantID is threaded from the caller (SubmitBuild's req.TenantID)
// to preserve the defense-in-depth tenant predicate.
//
// J-16 slice 3 (MEET-2026-07-04-001): this path deliberately does NOT stage a
// deploy.failed outbox event. A workflow-SUBMISSION failure is a platform
// infrastructure error (the build never ran) — a distinct class from
// deploy.failed (the build ran and failed), which the three build-EXECUTION-
// failure paths (complete / reconcile-retry / reaper) emit. The lock-free CAS
// here is intentional (ADR 2026-07-03-m9-5b); a transactional outbox emit would
// require a tx, reversing that ADR. Do NOT "fix" this into an emit — the
// exclusion is the ratified design, not a gap.
func (o *BuildOrchestrator) failQueuedBuild(parent context.Context, buildID, tenantID string, code events.FailureReason, reason string) {
	// The request may have ended (the client left, or the second resolution
	// outlived it); the build it created is failed anyway, on a context of its
	// own that keeps the request's values and a bound of its own.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), failQueuedBuildTimeout)
	defer cancel()
	failed, err := o.buildStore.UpdateStatusIfCurrent(ctx, buildID, tenantID, statemachine.BPhQueued, string(statemachine.BPEventFailed))
	if err != nil {
		slog.Error("submit build: failed to mark QUEUED build as FAILED",
			"build_id", buildID, "error", err)
		return
	}
	if failed == nil {
		// Another actor (the reaper, a cancellation) ended the build first; its
		// reason and its event stand.
		return
	}
	if err := o.buildStore.SetErrorMessage(ctx, nil, buildID, reason); err != nil {
		slog.Error("submit build: failed to set error message on failed build",
			"build_id", buildID, "error", err)
	}

	// Emit SSE build.failed so CLI gets notified
	eventData := events.SafeJSONMarshal(map[string]string{
		"build_id":    buildID,
		"status":      "failed",
		"reason":      reason,
		"reason_code": string(code),
		"error":       reason,
	})
	if _, err := o.eventStore.Append(ctx, buildID, "build.failed", eventData); err != nil {
		slog.Error("submit build: failed to emit build.failed SSE event",
			"build_id", buildID, "error", err)
	}
}

// failQueuedBuildTimeout bounds the writes that fail a build after its request ended.
const failQueuedBuildTimeout = 10 * time.Second

// requireStillQueued returns ErrBuildAlreadyCompleted, with the reason, when
// the build is no longer QUEUED: another actor ended it. When the build cannot
// be read (the request ended, the connection dropped), nothing says another
// actor ended it, so this submission fails it, from QUEUED only: an actor that
// ended it first keeps its outcome.
func (o *BuildOrchestrator) requireStillQueued(ctx context.Context, buildID, tenantID string) error {
	b, err := o.buildStore.GetByIDForTenant(ctx, tenantID, buildID)
	if err != nil {
		o.failQueuedBuild(ctx, buildID, tenantID, events.FailureBuildSubmit, fmt.Sprintf("the build could not be read back before its workflow: %v", err))
		return wrapSubmitBuildError(StageCreateBuild, fmt.Errorf("read build %s before its workflow: %w", buildID, err))
	}
	if b == nil || b.Status != string(statemachine.BPhQueued) {
		status := "gone"
		if b != nil {
			status = b.Status
		}
		return loopruntimeerrors.NewLoopRuntimeError(loopruntimeerrors.ErrBuildAlreadyCompleted.Code,
			fmt.Sprintf("Build %s was ended (%s) before its workflow started, by a cancellation or the queue timeout. Deploy again.", buildID, status))
	}
	return nil
}

// sameArchive reports whether rec is the archive of that digest and size; the
// object holding it may differ, after a collection and a republish.
func sameArchive(rec sourcearchive.Record, digest string, size int64) bool {
	return rec.Digest == digest && rec.Size == size
}

// resolveSource finds the archive the build of a source reference downloads. A
// reference with no archive is the caller's mistake (nothing was uploaded or
// staged under it) and is refused before a build exists.
func (o *BuildOrchestrator) resolveSource(ctx context.Context, tenantID, ref string) (sourcearchive.Record, error) {
	if o.sources == nil {
		return sourcearchive.Record{}, errors.New("submit build: the orchestrator has no source registry")
	}
	rec, err := o.sources.Lookup(ctx, tenantID, ref)
	if errors.Is(err, sourcearchive.ErrNotRecorded) {
		return sourcearchive.Record{}, loopruntimeerrors.ErrSourceNotFound
	}
	if err != nil {
		return sourcearchive.Record{}, fmt.Errorf("submit build: resolve source %s: %w", ref, err)
	}
	return rec, nil
}

// sourceFailureCode is the reason_code of a source that failed its second
// resolution: SOURCE_UNAVAILABLE only when it changed or is gone, PLATFORM_ERROR
// when the registry could not be read.
func sourceFailureCode(err error) events.FailureReason {
	if errors.Is(err, loopruntimeerrors.ErrSourceChanged) || errors.Is(err, loopruntimeerrors.ErrSourceNotFound) {
		return events.FailureSourceUnavailable
	}
	return events.FailurePlatform
}

// prepareRegistry creates the repository of every app of the build, when missing, and
// mints the build's push credential. A reused app's repository is ensured too: the call
// is idempotent and confirms the repository is still the tenant's. Both run
// under the tenant's identity, so a build cannot create or write another tenant's
// repository; and nothing relies on the registry creating a repository on push.
func (o *BuildOrchestrator) prepareRegistry(ctx context.Context, tenant string, projectRef naming.ProjectRef, plan deploycontracts.BuildPlan) ([]byte, error) {
	for _, app := range plan.Apps {
		if err := o.buildRegistry.EnsureRepository(ctx, tenant, projectRef, app.AppName); err != nil {
			return nil, fmt.Errorf("the repository of app %q: %w", app.AppName, err)
		}
	}
	config, err := o.buildRegistry.PushCredential(ctx, tenant)
	if err != nil {
		return nil, fmt.Errorf("the push credential: %w", err)
	}
	return config, nil
}

// refuseScaleToZeroOnOperatorCell refuses, before the build is stored, an app whose floor is 0
// in an environment its cell's operator delivers: that cell does not serve an app at zero yet
// (#2027), and the operator's render would refuse the deploy only after the build. The
// registration is read only when an app asks for zero.
func (o *BuildOrchestrator) refuseScaleToZeroOnOperatorCell(ctx context.Context, req deploycontracts.SubmitBuildRequest) error {
	if o.registrations == nil {
		return nil
	}
	for _, a := range req.Apps {
		if a.Autoscaling == nil || a.Autoscaling.MinReplicas != 0 {
			continue
		}
		registered, err := o.registrations.Registered(ctx, req.TenantID, req.ProjectID, req.Environment)
		if err != nil {
			return fmt.Errorf("submit build: read whether %s/%s is delivered by its cell's operator: %w", req.ProjectID, req.Environment, err)
		}
		if registered {
			return manifests.ScaleToZeroUnavailableOnOperatorCell(a.Name)
		}
		return nil
	}
	return nil
}
