// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package buildsadapter

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/builds"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/descriptor"
	"github.com/getloopscale/loop-runtime/api/internal/github"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

type refusingOrchestrator struct{ err error }

func (o refusingOrchestrator) SubmitBuild(context.Context, deploycontracts.SubmitBuildRequest) (*deploycontracts.SubmitBuildResponse, error) {
	return nil, o.err
}

func submitRefusedWith(t *testing.T, err error) error {
	t.Helper()
	a := &BuildSubmitterAdapter{Orchestrator: refusingOrchestrator{err: err}, Logger: slog.Default()}
	return a.SubmitBuildFromWebhook(context.Background(), github.WebhookBuildRequest{
		TenantID: "tenant-1", ProjectName: "project-1", Environment: "production", CommitSHA: "0123456789abcdef",
		RepoFullName: "acme/app", Descriptor: &descriptor.Descriptor{},
	})
}

// A build the platform refuses for what the commit asks was retried five times by
// the webhook inbox, each attempt a failed build (#879). Those refusals come back
// as github.BuildRefusedError, which the push turns into a failed commit status;
// a conflict or a fault of the platform does not.
func TestSubmitBuildFromWebhook_TellsARefusalFromAFailure(t *testing.T) {
	normalize := builds.NewSubmitBuildError(builds.ReasonBuildSubmitAppNormalizeFailed, builds.StageNormalizeApp,
		errors.New(`normalize app "web": unsupported app type "cron"`), "detail")
	cases := map[string]struct {
		err     error
		refused string
	}{
		"an app the platform cannot build": {normalize, `unsupported app type "cron"`},
		"a plan limit":                     {loopruntimeerrors.NewProjectsExceedPlan("free", 1, 1, "acct-1"), "upgrade"},
		"a deploy in progress":             {loopruntimeerrors.ErrDeployInProgress, ""},
		"a fault of the platform":          {loopruntimeerrors.ErrInternalError, ""},
		"an untyped error":                 {errors.New("argo: connection refused"), ""},
		"a later stage of the submission":  {builds.NewSubmitBuildError(builds.ReasonBuildSubmitUnknown, builds.StageSubmitWorkflow, errors.New("argo down"), "x"), ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			err := submitRefusedWith(t, c.err)
			var refused *github.BuildRefusedError
			isRefused := errors.As(err, &refused)
			if c.refused == "" {
				if isRefused {
					t.Fatalf("err = %v, want a failure the push retries, not a refusal", err)
				}
				if !errors.Is(err, c.err) {
					t.Errorf("err = %v, want it to wrap %v", err, c.err)
				}
				return
			}
			if !isRefused {
				t.Fatalf("err = %v, want a BuildRefusedError", err)
			}
			if !strings.Contains(strings.ToLower(refused.Reason), strings.ToLower(c.refused)) {
				t.Errorf("reason = %q, want it to mention %q", refused.Reason, c.refused)
			}
		})
	}
}
