// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package projects

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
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
	WorkflowCanceller WorkflowCanceller         // nil-safe: skips workflow cancel if not set
	Environments      ProjectDeleteEnvironments // nil-safe: when nil, the tenant keeps the project's environments
	Repositories      ProjectDeleteRepositories // nil-safe: when nil, the project's repository stays connected
	Registry          ProjectDeleteRegistry     // nil-safe: when nil, the project's image repositories stay
	Demands           ProjectDeleteDemands      // nil-safe: when nil, environment_demands rows stay
	Domains           ProjectDeleteDomains      // nil-safe: when nil, the project's custom domains stay
	// Retirement deletes the environments the cells' operators deliver before they leave the
	// tenant. nil-safe: when nil, no environment is registered for delivery (no outbox).
	Retirement *EnvironmentRetirement
}

// ProjectDeleteDemands forgets the CPU and memory an environment admitted on its
// cell (environment_demands, #1027), so an environment recreated under the same
// name is measured from nothing.
type ProjectDeleteDemands interface {
	DeleteEnvironmentDemand(ctx context.Context, tx db.DBTX, tenantID, projectID, env string) error
}

// ProjectDeleteRegistry is the tenant image registry as project deletion needs it (#1018):
// the repositories the registry holds under the project's id, by their path under the
// registry prefix, and deleting one with its images. A repository already gone counts as
// deleted.
type ProjectDeleteRegistry interface {
	RepositoriesOf(ctx context.Context, tenantID, projectID string) ([]string, error)
	DeleteRepository(ctx context.Context, repositoryPath string) error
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
	environments      ProjectDeleteEnvironments
	repositories      ProjectDeleteRepositories
	registry          ProjectDeleteRegistry
	demands           ProjectDeleteDemands
	domains           ProjectDeleteDomains
	retirement        *EnvironmentRetirement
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
		environments:      deps.Environments,
		repositories:      deps.Repositories,
		registry:          deps.Registry,
		demands:           deps.Demands,
		domains:           deps.Domains,
		retirement:        deps.Retirement,
	}
}

// Steps of a deletion, in order, as Delete reports them through ProjectDeleteInput.Progress.
const (
	StepStopDeploys          = "stop_deploys"
	StepCustomDomains        = "custom_domains"
	StepDeliveryRetirement   = "delivery_retirement"
	StepTenantEnvironments   = "tenant_environments"
	StepGitOpsPaths          = "gitops_paths"
	StepProjectLinks         = "project_links"
	StepRegistryRepositories = "registry_repositories"
	StepProjectRow           = "project_row"
)

// Delete removes a project, or one of its environments, in one attempt. The deletion worker
// calls it again after a failure (#1011), so every step is idempotent and an attempt that
// fails anywhere leaves what remains for the next one:
//
//  1. stop_deploys: per environment, under its lock, cancel the active builds and the
//     releases in flight and delete the environment target; then cancel the workflows.
//  2. custom_domains: hand the custom domains of the project, or of the environment, to the
//     domain provisioner, which takes their routes, certificates and zones away before it
//     deletes their rows; the attempt waits, and is taken again, until none is left. The
//     releases are cancelled by then, so the provisioner pushes nothing for them.
//  3. delivery_retirement: per environment its cells' operators deliver, the deletion
//     through the delivery outbox (EnvironmentRetirement): the attempt waits, and is taken
//     again, until every cell confirmed the retirement. The environment stays on the tenant
//     until then, because its entry's deletion marker is what the cells retire it under.
//  4. tenant_environments: take the environments off the tenant. The operator then deletes
//     their Argo CD Applications, and resources-finalizer takes the workloads down. No prune
//     sync is asked for: a cell whose Argo CD does not reconcile held every delete on
//     preprod, after the GitOps paths were gone and before this step (#1011).
//  5. gitops_paths: remove each environment's path from the tenant's GitOps repository.
//
// For the whole project, then:
//
//  6. project_links: the scaling configuration and the repository link.
//  7. registry_repositories: the image repositories the registry holds under the project id (#1018).
//  8. project_row: the project row. Its builds, releases and rollbacks keep their rows with
//     project_ref set to NULL (#908, #909).
func (d *ProjectDeleter) Delete(ctx context.Context, req ProjectDeleteInput) (*ProjectDeleteOutput, error) {
	progress := req.Progress
	if progress == nil {
		progress = func(string) {}
	}
	// CLAUDE.md "Project name vs project ID": builds, environment_targets and the GitOps
	// paths use the project name, not the UUID of the projects table.
	name := req.ProjectName
	if name == "" {
		name = req.ProjectID
	}
	envs, err := d.environmentsToDelete(ctx, req, name)
	if err != nil {
		return nil, err
	}
	result := &ProjectDeleteOutput{ProjectName: req.ProjectName, DeletedEnvironments: envs}

	progress(StepStopDeploys)
	for _, env := range envs {
		cancelled, err := d.stopEnvironment(ctx, req, name, env)
		if err != nil {
			return nil, fmt.Errorf("project delete: env %s: %w", env, err)
		}
		result.CancelledBuilds += cancelled
	}

	// Every step that waits is carried as far as it goes on each attempt: domains the
	// provisioner still removes do not hold back the retirement, nor one environment that waits
	// on its cells the others.
	var waiting []error
	if d.domains != nil {
		progress(StepCustomDomains)
		switch err := d.removeCustomDomains(ctx, req, name); {
		case errors.Is(err, ErrDeletionWaiting):
			waiting = append(waiting, err)
		case err != nil:
			return nil, err
		}
	}

	if d.retirement != nil {
		progress(StepDeliveryRetirement)
		for _, env := range envs {
			err := d.retirement.Retire(ctx, req, name, env)
			switch {
			case errors.Is(err, ErrDeletionWaiting):
				waiting = append(waiting, err)
			case err != nil:
				return nil, err
			}
		}
	}
	if len(waiting) > 0 {
		return nil, errors.Join(waiting...)
	}

	progress(StepTenantEnvironments)
	if err := d.removeFromTenant(ctx, req.TenantID, name, req.Environment); err != nil {
		return nil, err
	}

	progress(StepGitOpsPaths)
	for _, env := range envs {
		if err := d.removeGitOpsPath(ctx, req, name, env); err != nil {
			return nil, err
		}
	}
	if req.Environment != "" {
		return result, nil
	}

	progress(StepProjectLinks)
	// A future project of the same name must not inherit replicas or HPA state from this one
	// (it would read as REPLICAS_EXCEED_PLAN on a clean redeploy).
	if d.scalingStore != nil {
		if err := d.scalingStore.DeleteByProject(ctx, nil, req.TenantID, name); err != nil {
			return nil, fmt.Errorf("project delete: delete the scaling configuration of %s: %w", name, err)
		}
	}
	// The repository link is keyed by project name, not by the project row, so it outlives
	// the project unless it is removed here, and the repository could then never be connected
	// to another project (#456).
	if err := d.disconnectRepository(ctx, req.TenantID, name); err != nil {
		return nil, err
	}

	progress(StepRegistryRepositories)
	if err := d.deleteRegistryRepositories(ctx, req, name); err != nil {
		return nil, err
	}

	progress(StepProjectRow)
	if err := d.projectStore.DeleteProject(ctx, req.TenantID, req.ProjectID); err != nil {
		return nil, fmt.Errorf("project delete: delete the project row of %s (retried): %w", name, err)
	}
	return result, nil
}

// environmentsToDelete is the one environment asked for, or, for the whole project, the
// environments read when the delete was asked together with the targets and the live delivery
// environments that exist now.
// A project with neither still gets its production path removed: manifests can outlive
// their target (a database reset, or a deploy that never set one).
func (d *ProjectDeleter) environmentsToDelete(ctx context.Context, req ProjectDeleteInput, name string) ([]string, error) {
	if req.Environment != "" {
		return []string{req.Environment}, nil
	}
	targets, err := d.envTargetStore.ListByProject(ctx, req.TenantID, name)
	if err != nil {
		return nil, fmt.Errorf("project delete: list environments: %w", err)
	}
	set := map[string]bool{}
	for _, env := range req.Environments {
		set[env] = true
	}
	for _, t := range targets {
		set[t.Environment] = true
	}
	// An environment of a cell that delivers by operator can have no target: the preview
	// environment a project is created with, before any deploy of it. The outbox still holds it,
	// and the cell keeps its namespace until the deletion retires it there (#2030).
	if d.retirement != nil {
		delivered, err := d.retirement.Environments(ctx, req.TenantID, name)
		if err != nil {
			return nil, err
		}
		for _, env := range delivered {
			set[env] = true
		}
	}
	if len(set) == 0 {
		set["production"] = true
	}
	envs := make([]string, 0, len(set))
	for env := range set {
		envs = append(envs, env)
	}
	sort.Strings(envs)
	return envs, nil
}

// deleteRegistryRepositories deletes the image repositories the registry holds under the
// project's id. The registry is the record of them, so a retry finds the ones still there.
func (d *ProjectDeleter) deleteRegistryRepositories(ctx context.Context, req ProjectDeleteInput, name string) error {
	if d.registry == nil {
		return nil
	}
	repositories, err := d.registry.RepositoriesOf(ctx, req.TenantID, req.ProjectID)
	if err != nil {
		return fmt.Errorf("project delete: list the image repositories of %s: %w", name, err)
	}
	for _, repository := range repositories {
		if err := d.registry.DeleteRepository(ctx, repository); err != nil {
			return fmt.Errorf("project delete: delete the image repository %s: %w", repository, err)
		}
	}
	return nil
}

// removeFromTenant takes the project's environments off the tenant: the named one, or
// all of them when environment is empty. What takes the workload down is the operator
// deleting the Application once its entry leaves the tenant.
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

// stopEnvironment stops what still changes the environment, under its lock: the active
// builds, the releases in flight and the environment target. The workflows of the cancelled
// builds are cancelled after the lock, best effort. Returns the number of cancelled builds.
func (d *ProjectDeleter) stopEnvironment(ctx context.Context, req ProjectDeleteInput, name, env string) (int, error) {
	var cancelledBuilds int
	var workflowIDs []string
	err := d.locker.WithLock(ctx, req.TenantID, name, env, func(tx db.DBTX) error {
		cancelled, wfIDs, err := d.buildStore.CancelActiveBuilds(ctx, tx, req.TenantID, name, env)
		if err != nil {
			return fmt.Errorf("cancel active builds: %w", err)
		}
		cancelledBuilds = cancelled
		workflowIDs = wfIDs

		// ACTIVE or PENDING rows left behind would be what promote and rollback resolve to on
		// the next deploy, with stale commits.
		if d.releaseStore != nil {
			cancelledReleases, err := d.releaseStore.CancelAllByEnv(ctx, tx, req.TenantID, name, env)
			if err != nil {
				return fmt.Errorf("cancel releases cascade: %w", err)
			}
			if cancelledReleases > 0 {
				slog.Info("project delete: cancelled releases via state-machine cascade",
					"tenant_id", req.TenantID, "project", name, "environment", env, "cancelled", cancelledReleases)
			}
		}
		if err := d.envTargetStore.DeleteTarget(ctx, tx, req.TenantID, name, env); err != nil {
			return fmt.Errorf("delete environment target: %w", err)
		}
		if d.demands != nil {
			if err := d.demands.DeleteEnvironmentDemand(ctx, tx, req.TenantID, name, env); err != nil {
				return fmt.Errorf("delete admitted demand: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("project delete: lock phase: %w", err)
	}
	d.cancelWorkflows(ctx, workflowIDs, req.ProjectID, env)
	return cancelledBuilds, nil
}

// removeGitOpsPath removes {env}/{project} from the tenant's GitOps repository. A path that
// is already gone is a success, so a retry passes this step.
func (d *ProjectDeleter) removeGitOpsPath(ctx context.Context, req ProjectDeleteInput, name, env string) error {
	removeCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if _, err := d.gitops.Remove(removeCtx, deploycontracts.GitOpsRemoveOpts{
		TenantID:      req.TenantID,
		ProjectID:     name,
		Environment:   env,
		CorrelationID: req.CorrelationID,
	}); err != nil {
		return fmt.Errorf("project delete: remove the GitOps path %s/%s: %w", env, name, err)
	}
	return nil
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
