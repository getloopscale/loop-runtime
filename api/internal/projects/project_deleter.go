// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projects

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// WorkflowCanceller cancels Argo Workflows by ID.
// Used by ProjectDeleter to stop running builds during project deletion.
type WorkflowCanceller interface {
	Cancel(ctx context.Context, namespace, workflowID string) error
}

// ProjectDeleterDeps holds all dependencies for ProjectDeleter.
type ProjectDeleterDeps struct {
	BuildStore        db.BuildStore
	EnvTargetStore    store.EnvironmentTargetStore
	ReleaseStore      ProjectDeleteReleaseStore // nil-safe: when nil, skips release cascade-cancel (legacy callers)
	ProjectStore      ProjectDeleteProjectStore
	ScalingStore      ProjectDeleteScalingStore // nil-safe: when nil, skips app_scaling_config cascade
	Locker            deploycontracts.EnvironmentLocker
	GitOps            deploycontracts.GitOpsPusher
	WorkflowCanceller WorkflowCanceller                  // nil-safe: skips workflow cancel if not set
	Sync              deploycontracts.SyncRecoveryClient // nil-safe: skips ArgoCD sync trigger if not set
	Environments      ProjectDeleteEnvironments          // nil-safe: when nil, the tenant keeps the project's environments
	Repositories      ProjectDeleteRepositories          // nil-safe: when nil, the project's repository stays connected
}

// ProjectDeleteRepositories is the repository-link operation project deletion
// needs: disconnecting the project's GitHub repository (ISP). It answers
// ports.ErrRepositoryNotLinked when the project has no repository.
type ProjectDeleteRepositories interface {
	UnlinkRepository(ctx context.Context, tenantID, projectName string) error
}

// ProjectDeleteEnvironments is the tenant operation project deletion needs: taking
// the environments of the project off the tenant, one of them or, with an empty
// environment, all. That is what makes the operator delete the project's Argo CD
// Applications and their workloads (ISP).
type ProjectDeleteEnvironments interface {
	RemoveProjectEnvironments(ctx context.Context, tenantID, project, environment string) error
	// HasProjectEnvironment reports whether the tenant lists the environment of
	// the project. The operator keeps one Application per listed entry, so an
	// entry that is gone means there is no Application left to sync.
	HasProjectEnvironment(ctx context.Context, tenantID, project, environment string) (bool, error)
}

// ProjectDeleteProjectStore defines the project store operations needed by ProjectDeleter.
// Narrow store interface — separate from the broader project store consumed by
// the routes layer (ISP).
type ProjectDeleteProjectStore interface {
	DeleteProject(ctx context.Context, tenantID, projectID string) error
}

// ProjectDeleteReleaseStore is the release-store operation project deletion
// needs: cancelling every non-terminal release of an environment (ISP).
type ProjectDeleteReleaseStore interface {
	CancelAllByEnv(ctx context.Context, tx db.DBTX, tenantID, projectID, env string) (int, error)
}

// ProjectDeleteScalingStore is the scaling-store operation project deletion
// needs: removing the project's app_scaling_config rows (ISP).
type ProjectDeleteScalingStore interface {
	DeleteByProject(ctx context.Context, tx db.DBTX, tenantID, projectID string) error
}

// ProjectDeleter orchestrates project deletion across all layers.
type ProjectDeleter struct {
	buildStore        db.BuildStore
	envTargetStore    store.EnvironmentTargetStore
	releaseStore      ProjectDeleteReleaseStore
	projectStore      ProjectDeleteProjectStore
	scalingStore      ProjectDeleteScalingStore
	locker            deploycontracts.EnvironmentLocker
	gitops            deploycontracts.GitOpsPusher
	workflowCanceller WorkflowCanceller
	sync              deploycontracts.SyncRecoveryClient
	environments      ProjectDeleteEnvironments
	repositories      ProjectDeleteRepositories
}

// NewProjectDeleter creates a new ProjectDeleter with all dependencies injected.
func NewProjectDeleter(deps ProjectDeleterDeps) *ProjectDeleter {
	return &ProjectDeleter{
		buildStore:        deps.BuildStore,
		envTargetStore:    deps.EnvTargetStore,
		releaseStore:      deps.ReleaseStore,
		projectStore:      deps.ProjectStore,
		scalingStore:      deps.ScalingStore,
		locker:            deps.Locker,
		gitops:            deps.GitOps,
		workflowCanceller: deps.WorkflowCanceller,
		sync:              deps.Sync,
		environments:      deps.Environments,
		repositories:      deps.Repositories,
	}
}

// Delete removes a project from one or all environments.
//
// Flow for single environment:
//  1. Lock(tenant, project, env)
//  2. CancelActiveBuilds
//  3. DeleteTarget (environment_targets row)
//  4. Unlock
//  5. GitOps Remove (I/O outside lock — BLOCKER-2 pattern)
//  6. Remove the environment from the tenant
//
// Flow for all environments:
//  1. ListByProject -> get all envs
//  2. For each env: single-env flow
//  3. Remove the project's environments from the tenant
//  4. Delete project from projects table
func (d *ProjectDeleter) Delete(ctx context.Context, req ProjectDeleteInput) (*ProjectDeleteOutput, error) {
	result := &ProjectDeleteOutput{
		ProjectName:         req.ProjectName,
		DeletedEnvironments: []string{},
	}

	// CLAUDE.md "Project name vs project ID": builds and environment_targets store
	// the project name (from loopzero.yaml), not the UUID from the projects table.
	// All queries against these tables must use the name.
	projectNameForQueries := req.ProjectName
	if projectNameForQueries == "" {
		projectNameForQueries = req.ProjectID
	}

	if req.Environment != "" {
		// Single environment delete
		cancelled, err := d.deleteEnvironment(ctx, req, req.Environment)
		if err != nil {
			return nil, err
		}
		if err := d.removeFromTenant(ctx, req.TenantID, projectNameForQueries, req.Environment); err != nil {
			return nil, err
		}
		result.CancelledBuilds += cancelled
		result.DeletedEnvironments = append(result.DeletedEnvironments, req.Environment)
	} else {
		// All environments
		targets, err := d.envTargetStore.ListByProject(ctx, req.TenantID, projectNameForQueries)
		if err != nil {
			return nil, fmt.Errorf("project delete: list environments: %w", err)
		}

		for _, target := range targets {
			cancelled, err := d.deleteEnvironment(ctx, req, target.Environment)
			if err != nil {
				return nil, fmt.Errorf("project delete: env %s: %w", target.Environment, err)
			}
			result.CancelledBuilds += cancelled
			result.DeletedEnvironments = append(result.DeletedEnvironments, target.Environment)
		}

		// Fallback: if no environment_targets rows exist but the project was deployed,
		// manifests may still be in the GitOps repo (e.g. after DB reset, or if SetDesired
		// was never called). Remove from the default "production" environment as safety net.
		if len(targets) == 0 {
			slog.Warn("no environment_targets found for project — attempting gitops cleanup for production",
				"project_id", req.ProjectID, "tenant_id", req.TenantID, "correlation_id", req.CorrelationID)
			removeCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
			defer cancel()
			gitopsID := req.ProjectName
			if gitopsID == "" {
				gitopsID = req.ProjectID
			}
			_, gitErr := d.gitops.Remove(removeCtx, deploycontracts.GitOpsRemoveOpts{
				TenantID:      req.TenantID,
				ProjectID:     gitopsID,
				Environment:   "production",
				CorrelationID: req.CorrelationID,
			})
			if gitErr != nil {
				slog.Warn("gitops fallback remove failed (directory may not exist in gitops repo)",
					"project_id", req.ProjectID, "environment", "production", "error", gitErr)
			} else {
				result.DeletedEnvironments = append(result.DeletedEnvironments, "production")
			}
			// Always trigger ArgoCD sync after fallback — even if gitops.Remove
			// returned error, there may be orphaned K8s resources to prune.
			// finding-2026-05-26-dogfood-cleanup-prove-death-race: if a previous
			// broken Rollout left the app's operationState=Failed, the first
			// TriggerSync will hit ErrSyncOperationInProgress; terminate stuck
			// op + retry once so the prune actually executes.
			if d.sync != nil {
				argoAppName, nameErr := naming.ArgoAppName(req.TenantID, gitopsID, "production")
				if nameErr != nil {
					return nil, fmt.Errorf("project delete: fallback sync: %w", nameErr)
				}
				syncCtx, syncCancel := context.WithTimeout(ctx, 30*time.Second)
				defer syncCancel()
				syncErr := deploycontracts.TriggerSyncWithRecovery(syncCtx, d.sync, argoAppName, fallbackPruneSyncPolicy, slog.Default())
				if syncErr != nil {
					slog.Warn("argocd sync after fallback delete failed",
						"app", argoAppName, "error", syncErr)
				} else {
					slog.Info("argocd sync triggered after fallback gitops remove",
						"app", argoAppName, "project", req.ProjectName)
				}
			}
		}

		// Cascade: remove all app_scaling_config rows for this project so a
		// future project of the same name does not inherit replicas/HPA state
		// from its predecessor (which would surface as REPLICAS_EXCEED_PLAN
		// on a clean redeploy). nil-safe — legacy callers without ScalingStore
		// keep their existing behavior.
		if d.scalingStore != nil {
			scalingProjectID := projectNameForQueries
			if err := d.scalingStore.DeleteByProject(ctx, nil, req.TenantID, scalingProjectID); err != nil {
				slog.Warn("failed to delete scaling configs (non-fatal, may leave orphan rows)",
					"project_id", scalingProjectID, "error", err)
			}
		}

		// The project record stays when this fails, so the delete can be retried
		// while there is still something to remove.
		if err := d.removeFromTenant(ctx, req.TenantID, projectNameForQueries, ""); err != nil {
			return nil, err
		}

		// The repository link is keyed by project name, not by the project row,
		// so it outlives the project unless it is removed here, and the
		// repository could then never be connected to another project (#456).
		if err := d.disconnectRepository(ctx, req.TenantID, projectNameForQueries); err != nil {
			return nil, err
		}

		// All environments removed — delete the project record. Its builds,
		// releases and rollbacks need no step of their own: their project_ref
		// references the record ON DELETE SET NULL, so they stop being read
		// under the name, and a project recreated with it starts with no builds
		// (#908), no rollbacks and no release a rollback can target (#909).
		if err := d.projectStore.DeleteProject(ctx, req.TenantID, req.ProjectID); err != nil {
			slog.Warn("failed to delete project record (non-fatal, environments already cleaned)",
				"project_id", req.ProjectID, "error", err)
		}
	}

	return result, nil
}

// removeFromTenant takes the project's environments off the tenant: the named one, or
// all of them when environment is empty.
//
// The Application of an environment reads {env}/{project} in the GitOps repository,
// which deleteEnvironment removes, so its prune sync fails on "app path does not exist"
// and the workload stays up. What takes the workload down is the operator deleting the
// Application once its entry leaves the tenant.
func (d *ProjectDeleter) removeFromTenant(ctx context.Context, tenantID, project, environment string) error {
	if d.environments == nil {
		return nil
	}
	if err := d.environments.RemoveProjectEnvironments(ctx, tenantID, project, environment); err != nil {
		return fmt.Errorf("project delete: remove the environments of %s from the tenant (the workload is still running, retry the delete): %w",
			project, err)
	}
	return nil
}

// disconnectRepository removes the project's repository link. A project with no
// repository is fine. Any other failure stops the delete before the project
// record goes, so the project stays visible and the delete can be retried.
func (d *ProjectDeleter) disconnectRepository(ctx context.Context, tenantID, project string) error {
	if d.repositories == nil {
		return nil
	}
	err := d.repositories.UnlinkRepository(ctx, tenantID, project)
	if err == nil || errors.Is(err, ports.ErrRepositoryNotLinked) {
		return nil
	}
	return fmt.Errorf("project delete: disconnect the repository of %s (the project is kept, retry the delete): %w", project, err)
}

// applicationExpected reports whether the environment still has an Argo CD
// Application to prune. The tenant not listing it means the operator removed
// the Application, as it does after a deploy that failed, and a sync request
// for it is refused like bad credentials would be. A tenant that cannot be read
// counts as expected, so the sync is still requested and its failure reported.
func (d *ProjectDeleter) applicationExpected(ctx context.Context, tenantID, project, environment string) bool {
	if d.environments == nil {
		return true
	}
	listed, err := d.environments.HasProjectEnvironment(ctx, tenantID, project, environment)
	if err != nil {
		slog.Warn("project delete: could not read the tenant's environments, requesting the prune sync anyway",
			"tenant_id", tenantID, "project", project, "environment", environment, "error", err)
		return true
	}
	if !listed {
		slog.Info("project delete: the tenant no longer lists the environment, no Application to prune",
			"tenant_id", tenantID, "project", project, "environment", environment)
	}
	return listed
}

// deleteEnvironment deletes a single environment for a project.
// Returns the number of cancelled builds.
func (d *ProjectDeleter) deleteEnvironment(ctx context.Context, req ProjectDeleteInput, env string) (int, error) {
	var cancelledBuilds int
	var workflowIDs []string

	// CLAUDE.md "Project name vs project ID": builds store the project name
	// (from loopzero.yaml) as project_id, not the UUID from the projects table.
	// The advisory lock hash and CancelActiveBuilds query must use the same
	// value that the deploy flow uses — the project name.
	buildProjectID := req.ProjectName
	if buildProjectID == "" {
		buildProjectID = req.ProjectID // fallback to UUID if name unavailable
	}

	// Phase 1 (Lock): Cancel active builds + cascade-cancel releases + delete environment target
	err := d.locker.WithLock(ctx, req.TenantID, buildProjectID, env, func(tx db.DBTX) error {
		// Cancel active builds inside the lock (Rule 6)
		cancelled, wfIDs, err := d.buildStore.CancelActiveBuilds(ctx, tx, req.TenantID, buildProjectID, env)
		if err != nil {
			return fmt.Errorf("cancel active builds: %w", err)
		}
		cancelledBuilds = cancelled
		workflowIDs = wfIDs

		// Cascade-cancel non-terminal releases. Without this, ACTIVE/PENDING rows
		// linger in DB after the workload is gone — promote/rollback would resolve
		// to those zombie rows on the next deploy and use stale git commits.
		if d.releaseStore != nil {
			cancelledReleases, releaseErr := d.releaseStore.CancelAllByEnv(ctx, tx, req.TenantID, buildProjectID, env)
			if releaseErr != nil {
				return fmt.Errorf("cancel releases cascade: %w", releaseErr)
			}
			if cancelledReleases > 0 {
				slog.Info("project delete: cancelled releases via state-machine cascade",
					"tenant_id", req.TenantID, "project", buildProjectID, "environment", env,
					"cancelled", cancelledReleases)
			}
		}

		// Delete environment target (uses project name, not UUID — same as builds)
		if err := d.envTargetStore.DeleteTarget(ctx, tx, req.TenantID, buildProjectID, env); err != nil {
			return fmt.Errorf("delete environment target: %w", err)
		}

		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("project delete: lock phase: %w", err)
	}

	// Phase 2 (no lock): Cancel Argo Workflows + remove from GitOps — I/O outside the lock
	d.cancelWorkflows(ctx, workflowIDs, req.ProjectID, env)

	removeCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	// Use ProjectName for gitops path — the CLI sends the project name from
	// loopzero.yaml as project_id in the build request, so the gitops repo path is
	// {environment}/{projectName}/manifests.yaml (not {environment}/{projectID}/).
	gitopsProjectID := req.ProjectName
	if gitopsProjectID == "" {
		gitopsProjectID = req.ProjectID // fallback if name not available
	}
	_, gitErr := d.gitops.Remove(removeCtx, deploycontracts.GitOpsRemoveOpts{
		TenantID:      req.TenantID,
		ProjectID:     gitopsProjectID,
		Environment:   env,
		CorrelationID: req.CorrelationID,
	})
	if gitErr != nil {
		// FATAL: if manifests aren't removed from gitops, resources remain on the cluster
		// indefinitely. Failing here forces the user to retry instead of silently leaving
		// orphaned deployments that degrade ArgoCD Application health.
		return 0, fmt.Errorf("project delete: gitops remove failed for %s/%s (DB already cleaned, retry to remove manifests): %w",
			env, gitopsProjectID, gitErr)
	}
	if d.sync != nil && d.applicationExpected(ctx, req.TenantID, gitopsProjectID, env) {
		// Trigger ArgoCD sync with prune to remove K8s resources after gitops manifests
		// were deleted. Without this, manual-sync ArgoCD won't detect the removal.
		//
		// Plan 2026-05-19-drill-skills-rigor-restoration Bug D fix:
		// Previously this was `slog.Warn` (silent degradation) — caller received 200 OK
		// even when sync failed (e.g., DEPLOY_SERVICE_AUTH_FAILED), leaving zombie K8s
		// resources that drove ongoing infra bill until manual cleanup. Per CLAUDE.md
		// "gitops.Remove failure is FATAL" principle: sync failure is equally FATAL
		// because manifests-removed-from-Git + resources-still-running is identically
		// broken state (ArgoCD detect drift, can't reconcile).
		//
		// Fix: pruneSyncPolicy retries 3 times (1s, then 3s) to ride out transient
		// auth/network blips and terminates a stuck operation left by a broken
		// Rollout (finding-2026-05-26-dogfood-cleanup-prove-death-race); if still
		// failing, return error → caller emits 5xx + user sees "delete partially
		// failed, retry".
		argoAppName, nameErr := naming.ArgoAppName(req.TenantID, gitopsProjectID, env)
		if nameErr != nil {
			return cancelledBuilds, fmt.Errorf("project delete: prune sync: %w", nameErr)
		}
		syncCtx, syncCancel := context.WithTimeout(ctx, 30*time.Second)
		defer syncCancel()

		lastErr := deploycontracts.TriggerSyncWithRecovery(syncCtx, d.sync, argoAppName, pruneSyncPolicy, slog.Default())
		if lastErr == nil {
			slog.Info("argocd sync triggered after gitops remove",
				"app", argoAppName, "project", req.ProjectName, "environment", env)
		}
		if lastErr != nil {
			return cancelledBuilds, fmt.Errorf("project delete: argocd sync failed after 3 attempts for %s (gitops manifests removed but K8s resources remain — retry delete or sync ArgoCD app %s manually): %w",
				argoAppName, argoAppName, lastErr)
		}
	}

	return cancelledBuilds, nil
}

// pruneSyncPolicy drives the prune sync after a project's manifests leave GitOps.
// Every stuck failure terminates the operation immediately: the application is
// being emptied, so there is no peer sync worth waiting for. Three attempts with
// a 1s-then-3s backoff ride out a transient auth or network blip.
var pruneSyncPolicy = deploycontracts.SyncRecoveryPolicy{
	MaxAttempts:         3,
	MaxStuckAttempts:    3,
	TerminateAfterStuck: 1,
	Backoff: func(failures int, _ bool) time.Duration {
		backoff := time.Second
		for i := 1; i < failures; i++ {
			backoff *= 3
		}
		return backoff
	},
}

// fallbackPruneSyncPolicy is the best-effort variant used when no environment
// target exists: one attempt, plus one retry after terminating a stuck operation.
var fallbackPruneSyncPolicy = deploycontracts.SyncRecoveryPolicy{
	MaxAttempts:         1,
	MaxStuckAttempts:    2,
	TerminateAfterStuck: 1,
	Backoff:             func(int, bool) time.Duration { return time.Second },
}

// cancelWorkflows cancels Argo Workflows for cancelled builds (best-effort).
// Workflow cancel is I/O to the build cluster, so it runs outside the advisory lock.
// Failures are logged but do not block the delete operation.
func (d *ProjectDeleter) cancelWorkflows(ctx context.Context, workflowIDs []string, projectID, env string) {
	if d.workflowCanceller == nil || len(workflowIDs) == 0 {
		return
	}
	cancelCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	for _, wfID := range workflowIDs {
		if err := d.workflowCanceller.Cancel(cancelCtx, "argo", wfID); err != nil {
			slog.Warn("workflow cancel failed (best-effort)",
				"workflow_id", wfID, "project_id", projectID, "environment", env, "error", err)
		} else {
			slog.Info("cancelled workflow during project delete",
				"workflow_id", wfID, "project_id", projectID, "environment", env)
		}
	}
}
