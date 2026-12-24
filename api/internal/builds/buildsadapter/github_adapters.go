// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package buildsadapter

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/getloopscale/loop-runtime/api/internal/builds"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/github"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	errorshttp "github.com/getloopscale/loop-runtime/pkg/errors/http"
)

// BuildLookupAdapter bridges db.BuildStore → github.BuildLookup.
type BuildLookupAdapter struct {
	Store interface {
		buildByID
		buildApps
	}
}

func (a *BuildLookupAdapter) GetCommitSHA(ctx context.Context, buildID string) (string, error) {
	build, err := a.Store.GetByID(ctx, buildID)
	if err != nil || build == nil {
		return "", err
	}
	return build.CommitSHA, nil
}

// GetServedAppNames returns the build's apps that serve HTTP (a port), whose
// public URL the commit status can link.
func (a *BuildLookupAdapter) GetServedAppNames(ctx context.Context, buildID string) ([]string, error) {
	apps, err := a.Store.GetBuildApps(ctx, buildID)
	if err != nil {
		return nil, err
	}
	var served []string
	for _, app := range apps {
		if app.Port > 0 {
			served = append(served, app.Name)
		}
	}
	return served, nil
}

// buildSubmission is the orchestrator operation a push submits through.
// builds.BuildOrchestrator satisfies it.
type buildSubmission interface {
	SubmitBuild(ctx context.Context, req deploycontracts.SubmitBuildRequest) (*deploycontracts.SubmitBuildResponse, error)
}

// BuildSubmitterAdapter bridges github.BuildSubmitter → build.BuildOrchestrator.
type BuildSubmitterAdapter struct {
	Orchestrator buildSubmission
	Logger       *slog.Logger
}

func (a *BuildSubmitterAdapter) SubmitBuildFromWebhook(ctx context.Context, req github.WebhookBuildRequest) error {
	if req.Descriptor == nil {
		return fmt.Errorf("auto-deploy: no deploy descriptor parsed for %s", req.RepoFullName)
	}
	// The SHA comes from the webhook payload; it is validated here, before it
	// is sliced into the correlation id, so a malformed delivery is refused
	// instead of panicking the webhook goroutine.
	if len(req.CommitSHA) < correlationSHAPrefixLen {
		return fmt.Errorf("auto-deploy: commit SHA %q for %s is shorter than %d characters",
			req.CommitSHA, req.RepoFullName, correlationSHAPrefixLen)
	}

	// The push and the preview convert the descriptor the same way
	// (deploycontracts.ConvertDescriptorApps).
	apps := deploycontracts.ConvertDescriptorApps(req.Descriptor.Apps)

	a.Logger.Info("auto-deploy: submitting build",
		"project", req.ProjectName,
		"environment", req.Environment,
		"sha", req.CommitSHA,
		"apps", len(apps),
	)

	// GitHub delivers the push with no user and no tenant scope; the tenant
	// is the one the repository is linked to, resolved server-side. The
	// orchestrator's stores run on the request pool, whose tenant tables are
	// fail-closed under Row Level Security, so the submission acts in it.
	ctx = dbtx.WithTenantScope(ctx, req.TenantID)
	_, err := a.Orchestrator.SubmitBuild(ctx, deploycontracts.SubmitBuildRequest{
		TenantID:      req.TenantID,
		ProjectID:     req.ProjectName,
		Environment:   req.Environment,
		CommitSHA:     req.CommitSHA,
		Apps:          apps,
		CreatedBy:     fmt.Sprintf("github-push:%s", req.SenderLogin),
		CorrelationID: fmt.Sprintf("gh-push-%s-%s", req.RepoFullName, req.CommitSHA[:correlationSHAPrefixLen]),
		SourceDigest:  req.SourceDigest,
		SourceSize:    req.SourceSize,
	})
	if err != nil {
		err = fmt.Errorf("build submit failed: %w", err)
		if reason, ok := buildRefusal(err); ok {
			return &github.BuildRefusedError{Reason: reason, Err: err}
		}
		return err
	}

	a.Logger.Info("auto-deploy: build submitted successfully",
		"project", req.ProjectName,
		"sha", req.CommitSHA,
	)
	return nil
}

// buildRefusal says whether the orchestrator refused the build for what the
// commit asks, so that no later attempt builds it either, and how to tell the
// user (#879): an app the platform cannot build, or a domain refusal the API
// answers with a 4xx. A conflict (a deploy in progress, a lock), a timeout or a
// rate limit passes, and so does a fault of the platform.
func buildRefusal(err error) (string, bool) {
	if se, ok := builds.AsSubmitBuildError(err); ok {
		if se.Stage == builds.StageNormalizeApp {
			return se.Cause.Error(), true
		}
		return "", false
	}
	var refused *loopruntimeerrors.LoopRuntimeError
	if !errors.As(err, &refused) {
		return "", false
	}
	switch status := errorshttp.Status(refused); {
	case status < 400 || status >= 500:
		return "", false
	case status == http.StatusRequestTimeout, status == http.StatusConflict, status == http.StatusTooEarly, status == http.StatusTooManyRequests:
		return "", false
	}
	return refused.Message, true
}

// The ports these adapters satisfy, asserted at compile time.
var (
	_ github.BuildLookup    = (*BuildLookupAdapter)(nil)
	_ github.BuildSubmitter = (*BuildSubmitterAdapter)(nil)
)

// correlationSHAPrefixLen is how much of the commit SHA the push correlation id
// carries.
const correlationSHAPrefixLen = 8
