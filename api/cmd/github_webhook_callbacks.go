// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/github"
	ghwebhook "github.com/getloopscale/loop-runtime/api/internal/github/webhook"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/preview"
)

// linkedRepoLookup finds the project a GitHub repository is linked to.
type linkedRepoLookup interface {
	GetByRepo(ctx context.Context, repoFullName string) (*store.ProjectRepository, error)
}

// pushDeployer starts an auto-deploy for one push.
type pushDeployer interface {
	HandlePush(ctx context.Context, req github.PushRequest) error
}

// installationRegistry records GitHub App installations.
type installationRegistry interface {
	SaveInstallation(ctx context.Context, id int64, accountLogin, accountType string, tenantID *string) error
	DeleteInstallation(ctx context.Context, installationID int64) error
}

// newPushHandler returns the push-event callback. Tag and delete pushes, pushes
// to a non-default branch, and repositories that are not linked or have
// auto-deploy off are ignored deliberately and return nil. A failed repository
// lookup is NOT a deliberate ignore: it returns the error, so the delivery is
// recorded as failed and retried rather than handled. The lookup and the deploy
// both run under the dispatch context, so a deploy holds its webhook worker
// until it is done (#879).
func newPushHandler(repos linkedRepoLookup, deployer pushDeployer, logger *slog.Logger) func(context.Context, ghwebhook.PushEvent) error {
	return func(ctx context.Context, event ghwebhook.PushEvent) error {
		log := logger.With(
			"repo", event.Repository.FullName,
			"branch", event.Branch(),
			"sha", event.After,
			"sender", event.Sender.Login,
			"installation_id", event.Installation.ID,
		)
		if event.IsTag() || event.Deleted {
			log.Debug("github webhook: ignoring tag/delete push")
			return nil
		}
		if !event.IsDefaultBranch() {
			log.Info("github webhook: push to non-default branch (preview env not yet supported)")
			return nil
		}

		linked, err := repos.GetByRepo(ctx, event.Repository.FullName)
		if err != nil {
			return fmt.Errorf("github webhook: look up the project linked to %s: %w", event.Repository.FullName, err)
		}
		if linked == nil {
			log.Debug("github webhook: repo not linked to any project, ignoring")
			return nil
		}
		if !linked.AutoDeploy {
			log.Info("github webhook: auto-deploy disabled for this project")
			return nil
		}

		log = log.With("project", linked.ProjectName, "tenant", linked.TenantID)
		log.Info("github webhook: auto-deploy triggered")
		commitMsg := ""
		if event.HeadCommit != nil {
			commitMsg = event.HeadCommit.Message
		}
		// The deploy runs inside the delivery, on one of the webhook workers,
		// so the pool bounds how many run at once and a failure is retried
		// (#879). The dispatch context is cancelled on shutdown and covers
		// the 20 minutes a push may wait for an environment that is deploying.
		if err := deployer.HandlePush(ctx, github.PushRequest{
			RepoFullName: event.Repository.FullName, Branch: event.Branch(), CommitSHA: event.After,
			InstallationID: event.Installation.ID, TenantID: linked.TenantID, ProjectName: linked.ProjectName,
			CommitMessage: commitMsg, SenderLogin: event.Sender.Login,
		}); err != nil {
			return fmt.Errorf("github webhook: auto-deploy of %s: %w", event.Repository.FullName, err)
		}
		return nil
	}
}

// newInstallationHandler returns the installation-event callback. A failure to
// record or remove the installation is returned, never logged-and-acknowledged:
// a stale installation row is otherwise permanent and invisible.
func newInstallationHandler(installs installationRegistry, logger *slog.Logger) func(context.Context, ghwebhook.InstallationEvent) error {
	return func(ctx context.Context, event ghwebhook.InstallationEvent) error {
		logger.Info("github webhook: installation event",
			"action", event.Action,
			"installation_id", event.Installation.ID,
			"account", event.Installation.Account.Login,
		)
		switch event.Action {
		case "created":
			if err := installs.SaveInstallation(ctx,
				event.Installation.ID, event.Installation.Account.Login,
				event.Installation.Account.Type, nil); err != nil {
				return fmt.Errorf("github webhook: save installation %d: %w", event.Installation.ID, err)
			}
		case "deleted":
			if err := installs.DeleteInstallation(ctx, event.Installation.ID); err != nil {
				return fmt.Errorf("github webhook: delete installation %d: %w", event.Installation.ID, err)
			}
		}
		return nil
	}
}

// newPreviewLifecycle builds the preview service behind the PR webhook. It
// returns the service as the interface the deployer consumes, and a nil
// interface — not a typed nil — when construction fails, so the caller's nil
// check means what it says.
func newPreviewLifecycle(deps preview.PreviewServiceDeps) (github.PreviewLifecycleService, error) {
	svc, err := preview.NewPreviewService(deps)
	if err != nil {
		return nil, err
	}
	return tenantScopedPreviews{inner: svc}, nil
}

// tenantScopedPreviews runs each preview operation the PR webhook asks for in
// the scope of the tenant the preview belongs to. GitHub delivers the event
// with no user and no tenant scope; the tenant is the one the repository is
// linked to, resolved server-side. The preview service's stores run on the
// request pool, whose tenant tables are fail-closed under Row Level Security —
// unscoped, a preview was neither created nor torn down.
type tenantScopedPreviews struct {
	inner github.PreviewLifecycleService
}

func (p tenantScopedPreviews) CreatePreview(ctx context.Context, req ports.CreatePreviewRequest) (*ports.Preview, error) {
	return p.inner.CreatePreview(dbtx.WithTenantScope(ctx, req.TenantID()), req)
}

func (p tenantScopedPreviews) DeletePreviewByPR(ctx context.Context, tenantID, projectID string, prNumber int) error {
	return p.inner.DeletePreviewByPR(dbtx.WithTenantScope(ctx, tenantID), tenantID, projectID, prNumber)
}
