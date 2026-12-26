// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"github.com/getloopscale/loop-runtime/pkg/id"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// PromotionReleaseStore abstracts release persistence for the promotion orchestrator (DIP).
type PromotionReleaseStore interface {
	GetActiveByEnv(ctx context.Context, tenantID, projectID, env string) (*db.Release, error)
	Create(ctx context.Context, tx db.DBTX, release *db.Release) error
	UpdateStatus(ctx context.Context, tx db.DBTX, id string, event string) (*db.Release, error)
	// SetGitCommit persists the gitops commit SHA so the SyncCallbackActivator
	// can match a sync notification to this release. Without it, the activator
	// drops the callback (revision guard).
	SetGitCommit(ctx context.Context, tx db.DBTX, id string, commitSHA string) error
	// GetByIDForTenant re-fetches a release by ID, scoped by tenant. Used by the
	// Sprint B T2.1 INSIDE-lock re-verify in Phase 5 (ADR D2). Mirrors the
	// reference pattern in rollback_orchestrator.go:208-225.
	GetByIDForTenant(ctx context.Context, tenantID, releaseID string) (*db.Release, error)
}

// PromotionEnvTargetStore abstracts environment target operations for promotion (DIP).
type PromotionEnvTargetStore interface {
	Get(ctx context.Context, tenantID, projectID, env string) (*store.EnvironmentTarget, error)
	SetDesired(ctx context.Context, tx db.DBTX, tenantID, projectID, env, releaseID, updatedBy, correlationID string) error
}

// PromotionGitOpsPusher abstracts manifest push to gitops repo (DIP).
type PromotionGitOpsPusher interface {
	Push(ctx context.Context, opts deploycontracts.GitOpsPushOpts) (string, error)
}

// ReleaseRenderer renders the manifests of a release for the environment the
// release names, from what that environment has: its secrets' names, hosts,
// custom domains and saved scaling. A saved scale is delivered through the same
// renderer (scaling.ReleaseScaler).
type ReleaseRenderer interface {
	RenderRelease(ctx context.Context, release *db.Release) (string, error)
}

// PromotionSyncClient abstracts ArgoCD sync operations (DIP).
type PromotionSyncClient interface {
	TriggerSync(ctx context.Context, appName string) error
}

// AppExposure names one app of a release in one environment.
type AppExposure struct {
	TenantID    string
	Project     string
	Environment string
	AppName     string
	ServicePort int32
}

// PromotionAppExposer makes an app reachable in an environment: it ensures the
// application resource on the management cluster, from which the app operator
// keeps the route the edge reads. The deploy path does the same for the apps
// of a build (builds.ApplicationCREnsurer).
type PromotionAppExposer interface {
	ExposeApp(ctx context.Context, in AppExposure) error
}

// PromotionSecretResyncer writes the secrets stored for an environment to its
// cluster. The deploy path uses the same one (buildshttp.SecretResyncer).
type PromotionSecretResyncer interface {
	ResyncEnv(ctx context.Context, tenantID, projectID, env string) error
}

// PromotionByOperator is the promote of the environments registered for delivery
// (OperatorPromote).
type PromotionByOperator interface {
	ByOperator(ctx context.Context, tenantID, projectID, fromEnv, toEnv string) (bool, error)
	Promote(ctx context.Context, req PromotionRequest, source *db.Release) (OperatorPromotion, error)
}

// PromotionOrchestratorDeps contains all dependencies for the promotion orchestrator.
type PromotionOrchestratorDeps struct {
	// Operator promotes between environments registered for delivery, through the outbox.
	// Nil leaves every promote on the GitOps path, for installs without a database.
	Operator PromotionByOperator

	// Apps exposes the promoted apps in the target environment. Nil skips it,
	// for installs without a management cluster client.
	Apps PromotionAppExposer
	// SecretResync writes the target's stored secrets to its cluster, and
	// Secrets confirms they arrived, before the manifests are pushed. Nil skips
	// the step, for installs without a secret syncer.
	SecretResync PromotionSecretResyncer
	Secrets      deploycontracts.EnvironmentSecrets

	Releases   PromotionReleaseStore
	EnvTargets PromotionEnvTargetStore
	Renderer   ReleaseRenderer
	GitPusher  PromotionGitOpsPusher
	Sync       PromotionSyncClient
	Locker     deploycontracts.EnvironmentLocker
	BaseDomain string
	// PublicDomain is the canonical wildcard domain used to compose user-facing
	// Live URLs (e.g., "prod-dev.getloopscale.app"). When non-empty it takes
	// precedence over BaseDomain in the response URL — mirroring the post-#61
	// retrofit applied to ReleaseConvergenceLoop + SyncCallbackActivator
	// (setup_orchestrator.go:296-302). BaseDomain is the internal cluster
	// domain (e.g., "loop-runtime.local") and was previously leaking into the promote
	// response — Red Team loop-console#120 sub-finding 3 (regression of #61 on
	// the promote path which was missed during the original retrofit).
	PublicDomain string
	Logger       *slog.Logger
}

// PromotionRequest contains the inputs for a promotion operation.
type PromotionRequest struct {
	TenantID      string
	ProjectID     string
	ProjectName   string
	FromEnv       string
	ToEnv         string
	CorrelationID string
	UserID        string
}

// PromotionResult contains the outcome of a promotion operation.
type PromotionResult struct {
	PromotionID   string
	SourceRelease *db.Release
	NewRelease    *db.Release
	FromEnv       string
	ToEnv         string
	URL           string
}

// PromotionOrchestrator coordinates the release promotion workflow.
type PromotionOrchestrator struct {
	deps PromotionOrchestratorDeps
}

// NewPromotionOrchestrator creates a new PromotionOrchestrator.
func NewPromotionOrchestrator(deps PromotionOrchestratorDeps) *PromotionOrchestrator {
	return &PromotionOrchestrator{deps: deps}
}

// Promote executes the promotion workflow:
// 1. Validate from != to
// 2. Validate source environment has an ACTIVE release
// 3. Lock target environment
// 4. Render the source's build for the target environment
// 5. Push manifests to target environment path in gitops
// 6. Create new release in target environment with PENDING status
// 7. Trigger ArgoCD sync (release activation happens via sync callback)
func (o *PromotionOrchestrator) Promote(ctx context.Context, req PromotionRequest) (*PromotionResult, error) {
	logger := o.deps.Logger.With(
		"tenant_id", req.TenantID,
		"project_id", req.ProjectID,
		"from_env", req.FromEnv,
		"to_env", req.ToEnv,
		"correlation_id", req.CorrelationID,
	)

	// Validate from != to
	if req.FromEnv == req.ToEnv {
		return nil, loopruntimeerrors.ErrSameEnvironment
	}

	// The path of both environments, before anything is read for either of them: a promote
	// between two environments the cell operator delivers goes through the outbox, and one
	// between an operator environment and a GitOps one is refused.
	byOperator := false
	if o.deps.Operator != nil {
		var err error
		if byOperator, err = o.deps.Operator.ByOperator(ctx, req.TenantID, req.ProjectID, req.FromEnv, req.ToEnv); err != nil {
			return nil, err
		}
	}

	// Validate source environment has an ACTIVE release (outside lock — read-only)
	sourceRelease, err := o.deps.Releases.GetActiveByEnv(ctx, req.TenantID, req.ProjectID, req.FromEnv)
	if err != nil {
		return nil, fmt.Errorf("promote: get active release from %s: %w", req.FromEnv, err)
	}
	if sourceRelease == nil {
		return nil, loopruntimeerrors.ErrNoActiveRelease
	}

	if byOperator {
		return o.promoteByOperator(ctx, logger, req, sourceRelease)
	}

	if err := o.deliverTargetSecrets(ctx, logger, req); err != nil {
		return nil, err
	}

	promotionID := "promo-" + id.GenerateReleaseID()
	var newRelease *db.Release
	var manifests string

	// Lock target environment and create the new release
	err = o.deps.Locker.WithLock(ctx, req.TenantID, req.ProjectID, req.ToEnv, func(tx db.DBTX) error {
		// Create new release in target environment.
		// V9 L17 fix: create as READY (not PENDING). The post-push transition
		// at line ~211 dispatches GitMirrorCompleted which the release state
		// machine only allows from READY → PENDING. Creating as PENDING
		// directly here caused the post-push UpdateStatus to fail with
		// INVALID_TRANSITION (→ HTTP 409 → CLI mis-translates to
		// DEPLOY_IN_PROGRESS, hiding the real bug).
		// The "PENDING by default" assumption pre-dates the state machine
		// hardening; the canonical lifecycle is READY → (push) →
		// GitMirrorCompleted → PENDING → (sync) → SyncCompleted → ACTIVE.
		newRelease = &db.Release{
			// 2026-06-30 (closes Red Team loop-console#120 sub-finding 2):
			// id.GenerateReleaseID() ALREADY includes the canonical "rel-"
			// prefix per pkg/id/id.go:40 ("rel-{16hex}"). The manual prefix
			// concatenation here produced "rel-rel-{16hex}" — failing
			// id.IsValidReleaseID() and confusing downstream consumers.
			// PG releases.id has no CHECK constraint enforcing the format
			// (migrations/000001_initial_schema.up.sql:156), so the malformed
			// ID persisted silently — the bug was invisible at the DB layer.
			ID:            id.GenerateReleaseID(),
			BuildID:       sourceRelease.BuildID,
			TenantID:      req.TenantID,
			ProjectID:     req.ProjectID,
			Environment:   req.ToEnv,
			Status:        "READY",
			CorrelationID: req.CorrelationID,
			CreatedBy:     req.UserID,
			Apps:          sourceRelease.Apps,
			// What is recorded about the image follows the image. A custom domain
			// is provisioned from ImageDigest (#622).
			ImageDigest:              sourceRelease.ImageDigest,
			ImageSignature:           sourceRelease.ImageSignature,
			ImageSignedAt:            sourceRelease.ImageSignedAt,
			ImageAttestationRekorURL: sourceRelease.ImageAttestationRekorURL,
		}

		// Rendered for the target, never copied from the source: whatever
		// belongs to an environment has to come from that environment (#618,
		// #621). It happens under the lock that creates the release, because
		// from then on the domain provisioner and a scale wait for the release
		// in flight, so neither can change what was read here before the push.
		// A render that fails leaves no release behind.
		var renderErr error
		if manifests, renderErr = o.deps.Renderer.RenderRelease(ctx, newRelease); renderErr != nil {
			return fmt.Errorf("promote: render manifests for %s: %w", req.ToEnv, renderErr)
		}
		// The release records what it is delivered with, as a deploy's does: the target's
		// render. The source's artifacts are its own environment's (#1624).
		artifacts, marshalErr := json.Marshal(map[string]string{"manifests": manifests})
		if marshalErr != nil {
			return fmt.Errorf("promote: marshal artifacts for %s: %w", req.ToEnv, marshalErr)
		}
		newRelease.Artifacts = artifacts

		if err := o.deps.Releases.Create(ctx, tx, newRelease); err != nil {
			return fmt.Errorf("promote: create release in %s: %w", req.ToEnv, err)
		}

		// Set desired release pointer for target environment
		if err := o.deps.EnvTargets.SetDesired(ctx, tx, req.TenantID, req.ProjectID, req.ToEnv, newRelease.ID, req.UserID, req.CorrelationID); err != nil {
			return fmt.Errorf("promote: set desired release in %s: %w", req.ToEnv, err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	// Push manifests to target environment path in gitops
	commitSHA, err := o.deps.GitPusher.Push(ctx, deploycontracts.GitOpsPushOpts{
		TenantID:      req.TenantID,
		ProjectID:     req.ProjectID,
		Environment:   req.ToEnv,
		Manifests:     manifests,
		BuildID:       sourceRelease.BuildID,
		ReleaseID:     newRelease.ID,
		CorrelationID: req.CorrelationID,
	})
	if err != nil {
		return nil, fmt.Errorf("promote: push manifests to %s: %w", req.ToEnv, err)
	}

	logger.Info("promotion manifests pushed",
		"source_release", sourceRelease.ID,
		"new_release", newRelease.ID,
		"commit_sha", commitSHA,
	)

	// Persist the gitops commit and transition the release READY → PENDING.
	// Without this transition the convergence loop never activates the new
	// release (it scans only PENDING rows), so promote completes successfully
	// at the K8s level but the DB pointer never moves and downstream commands
	// (rollback, status, the next promote) see no ACTIVE row in the target.
	// Mirrors container_delivery.go phaseACreateRelease post-Push behavior.
	transitionErr := o.deps.Locker.WithLock(ctx, req.TenantID, req.ProjectID, req.ToEnv, func(tx db.DBTX) error {
		// Sprint B T2.1 (ADR D2): INSIDE-lock re-verify. Between Lock1 (where
		// newRelease was created in READY state per L17 fix) and Lock2, another
		// concurrent promote / rollback can have transitioned it (race window =
		// the gitops Push between locks). Mirror the rollback_orchestrator
		// Phase 5 pattern (lines 208-225): re-fetch the row, assert the
		// expected source state, abort deterministically with INVALID_TRANSITION
		// → HTTP 409 on mismatch.
		//
		// EC-4 (plan v1.1): target of the re-verify is newRelease (not
		// sourceRelease). The race we close is two promotes both creating
		// rows in the target env and both attempting GitMirrorCompleted on
		// THEIR OWN row — but only one Lock2 holder at a time can call
		// SetGitCommit. The canonical race signal is fresh.Status != READY
		// OR fresh.GitCommit non-empty (another Lock2 holder already
		// advanced the row).
		fresh, fetchErr := o.deps.Releases.GetByIDForTenant(ctx, req.TenantID, newRelease.ID)
		if fetchErr != nil {
			return fmt.Errorf("promote: re-fetch target release inside Lock2: %w", fetchErr)
		}
		if fresh == nil {
			return loopruntimeerrors.NewInvalidTransition("READY", fmt.Sprintf(
				"CONCURRENT_PROMOTE: release %s deleted between Lock1 and Lock2", newRelease.ID))
		}
		if fresh.Status != "READY" {
			return loopruntimeerrors.NewInvalidTransition(fresh.Status, fmt.Sprintf(
				"CONCURRENT_PROMOTE: release %s no longer READY (current: %s); another promote raced",
				newRelease.ID, fresh.Status))
		}
		if fresh.GitCommit != "" && commitSHA != "" && fresh.GitCommit != commitSHA {
			return loopruntimeerrors.NewInvalidTransition("READY", fmt.Sprintf(
				"CONCURRENT_PROMOTE: release %s GitCommit already set to %s; another Lock2 holder advanced first",
				newRelease.ID, fresh.GitCommit))
		}

		if commitSHA != "" {
			if err := o.deps.Releases.SetGitCommit(ctx, tx, newRelease.ID, commitSHA); err != nil {
				return fmt.Errorf("set git commit: %w", err)
			}
		}
		// V9 L17: capture the updated release so callers (and tests)
		// observe the post-transition state (PENDING) rather than the
		// stale in-memory READY snapshot. Without this, the orchestrator
		// returned the release with its initial in-memory state, hiding
		// the actual DB state from downstream consumers.
		updated, err := o.deps.Releases.UpdateStatus(ctx, tx, newRelease.ID, string("GitMirrorCompleted"))
		if err != nil {
			return fmt.Errorf("transition release READY → PENDING: %w", err)
		}
		if updated != nil {
			newRelease = updated
		}
		return nil
	})
	if transitionErr != nil {
		// The manifests are pushed, so a lock timeout here did not leave the promote undone.
		// LOCK_TIMEOUT tells the client the change was not made and to send the request again (#1441);
		// a repeat would promote a second time. The cause is kept as text, not as the type.
		if errors.Is(transitionErr, loopruntimeerrors.ErrLockTimeout) {
			return nil, fmt.Errorf("promote: manifests for %s pushed as commit %s, but recording them timed out on the environment lock: %v",
				req.ToEnv, commitSHA, transitionErr)
		}
		return nil, fmt.Errorf("promote: post-push transition for %s: %w", req.ToEnv, transitionErr)
	}

	// Trigger ArgoCD sync — the sync callback will activate the release
	appName, nameErr := naming.ArgoAppName(req.TenantID, req.ProjectID, req.ToEnv)
	if nameErr != nil {
		return nil, fmt.Errorf("promote: argocd application name for %s: %w", req.ToEnv, nameErr)
	}
	if err := o.deps.Sync.TriggerSync(ctx, appName); err != nil {
		logger.Error("promote: sync trigger failed — release will be activated by convergence loop",
			"app_name", appName,
			"error", err,
		)
		// Do not fail the promotion — the convergence loop will pick it up
	}

	o.exposeApps(ctx, logger, req, newRelease)

	// 2026-06-30 (closes Red Team loop-console#120 sub-finding 3 — #61 regression
	// on promote path): prefer PublicDomain over BaseDomain so the response URL
	// is the canonical user-facing Live URL ("prod-dev.getloopscale.app") not the
	// internal cluster placeholder ("loop-runtime.local"). Fallback to BaseDomain
	// preserves back-compat for setups (local Tilt dev) where LOOP_RUNTIME_PUBLIC_DOMAIN
	// is unset. Mirrors the canonical pattern at setup_orchestrator.go:296-302
	// already applied to ReleaseConvergenceLoop + SyncCallbackActivator.
	//
	// 2026-07-01 (closes Red Team loop-console#159): switch from the simplified
	// legacy formula `{ProjectName}-{ToEnv}.{domain}` (which produced hostnames
	// like `loopzerokit-example-production.prod-dev.getloopscale.app` that Traefik 404'd
	// because they lacked the tenant + entryApp segments) to the FAANG canonical
	// naming.AppURL(tenantID, projectID, entryApp, envName, publicDomain) — the
	// SAME formula the IngressRoute renderer + status.go already use. EntryApp
	// is resolved from newRelease.Apps via the canonical
	// naming.ResolveEntryAppFromApps SoT (server > frontend non-static > empty).
	// When entryApp resolves empty (worker-only / static-only release) URL is
	// suppressed — fail-closed matches status.go's ADR D3 pattern (dashboard
	// then renders "URL pending"). Pre-fix: promote reported success + URL
	// that 404s; post-fix: promote emits the same URL that serves.
	url := entryAppURL(req.TenantID, req.ProjectName, req.ToEnv, newRelease.Apps,
		UserFacingDomain(o.deps.PublicDomain, o.deps.BaseDomain))

	logger.Info("promotion completed",
		"promotion_id", promotionID,
		"source_release", sourceRelease.ID,
		"new_release", newRelease.ID,
		"from_env", req.FromEnv,
		"to_env", req.ToEnv,
	)

	return &PromotionResult{
		PromotionID:   promotionID,
		SourceRelease: sourceRelease,
		NewRelease:    newRelease,
		FromEnv:       req.FromEnv,
		ToEnv:         req.ToEnv,
		URL:           url,
	}, nil
}

// deliverTargetSecrets puts the target environment's secrets in its cluster
// before any pod of the promoted release starts, as a deploy does. A secret set
// before the environment existed is only stored until then, and a pod reads its
// secrets once, when it starts (#618).
//
// A secret that cannot be written is logged, as in a deploy. One the secret
// store does not deliver in time stops the promote before a release exists.
func (o *PromotionOrchestrator) deliverTargetSecrets(ctx context.Context, logger *slog.Logger, req PromotionRequest) error {
	if o.deps.SecretResync != nil {
		if err := o.deps.SecretResync.ResyncEnv(ctx, req.TenantID, req.ProjectID, req.ToEnv); err != nil {
			logger.Warn("promote: some secrets of the target environment were not written to its cluster", "error", err)
		}
	}
	if o.deps.Secrets == nil {
		return nil
	}
	err := o.deps.Secrets.AwaitDelivered(ctx, req.TenantID, req.ProjectID, req.ToEnv)
	var undelivered *deploycontracts.SecretsNotDeliveredError
	if errors.As(err, &undelivered) {
		logger.Error("promote stopped: the target environment's secrets did not reach the cluster",
			"secret_store", undelivered.Store, "external_secret", undelivered.ExternalSecret, "error", err)
		return &loopruntimeerrors.LoopRuntimeError{
			Code: loopruntimeerrors.ErrSecretsBackendUnavailable.Code,
			Message: fmt.Sprintf("The secrets of %s did not reach its cluster in time, so nothing was promoted and what runs there did not change. Promote again.",
				req.ToEnv),
			Cause: err,
		}
	}
	if err != nil {
		return fmt.Errorf("promote: confirm the secrets of %s: %w", req.ToEnv, err)
	}
	return nil
}

// exposeApps makes every app of the promoted release reachable in the target
// environment. The manifests alone run the workload; the public route comes
// from the application resource a deploy ensures and a promote did not, so a
// promoted environment answered 404 on its own host (#124).
//
// A failure is logged and does not fail the promote: the release is delivered
// by then, and the next promote or deploy to the environment ensures it again.
func (o *PromotionOrchestrator) exposeApps(ctx context.Context, logger *slog.Logger, req PromotionRequest, rel *db.Release) {
	if o.deps.Apps == nil || rel == nil || rel.Apps == nil {
		return
	}
	var apps []db.BuildAppSpec
	if err := json.Unmarshal(rel.Apps, &apps); err != nil {
		logger.Error("promote: the release's app list could not be read, so its apps were not exposed in the target environment",
			"release_id", rel.ID, "to_env", req.ToEnv, "error", err)
		return
	}
	for _, app := range apps {
		port := int32(app.Port)
		if port == 0 {
			port = 80
		}
		in := AppExposure{TenantID: req.TenantID, Project: req.ProjectID, Environment: req.ToEnv, AppName: app.Name, ServicePort: port}
		if err := o.deps.Apps.ExposeApp(ctx, in); err != nil {
			logger.Error("promote: the app could not be exposed in the target environment; it runs without a public route",
				"release_id", rel.ID, "app", app.Name, "to_env", req.ToEnv, "error", err)
			continue
		}
		logger.Info("promote: app exposed in the target environment", "app", app.Name, "to_env", req.ToEnv)
	}
}

// promoteByOperator promotes between two environments the cell operator delivers: the
// target's release and a revision rendered from the target's own configuration are recorded
// through the outbox, and the target's cell takes the revision from there. Nothing is pushed
// to GitOps, synced or exposed through the management cluster: the cell routes its own apps,
// and the target's secrets reach it by reference, as a deploy's do.
func (o *PromotionOrchestrator) promoteByOperator(ctx context.Context, logger *slog.Logger, req PromotionRequest, sourceRelease *db.Release) (*PromotionResult, error) {
	promoted, err := o.deps.Operator.Promote(ctx, req, sourceRelease)
	if err != nil {
		return nil, err
	}
	logger.Info("promotion asked of the delivery outbox",
		"source_release", sourceRelease.ID,
		"new_release", promoted.Release.ID,
		"environment_uid", promoted.Answer.EnvironmentUID,
		"operation_id", promoted.Answer.OperationID,
		"revision", promoted.Answer.Revision,
		"state", promoted.Answer.State,
	)
	return &PromotionResult{
		PromotionID:   "promo-" + promoted.Answer.OperationID,
		SourceRelease: sourceRelease,
		NewRelease:    promoted.Release,
		FromEnv:       req.FromEnv,
		ToEnv:         req.ToEnv,
		URL: entryAppURL(req.TenantID, req.ProjectName, req.ToEnv, promoted.Release.Apps,
			UserFacingDomain(o.deps.PublicDomain, o.deps.BaseDomain)),
	}, nil
}
