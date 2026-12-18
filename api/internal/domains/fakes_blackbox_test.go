// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package domains_test

import (
	"context"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
)

// fakeGitOpsPusher implements deploycontracts.GitOpsPusher.
type fakeGitOpsPusher struct {
	pushErr   error
	pushed    []deploycontracts.GitOpsPushOpts
	commitSHA string
}

func (f *fakeGitOpsPusher) Push(ctx context.Context, opts deploycontracts.GitOpsPushOpts) (string, error) {
	f.pushed = append(f.pushed, opts)
	if f.pushErr != nil {
		return "", f.pushErr
	}
	if f.commitSHA != "" {
		return f.commitSHA, nil
	}
	return "abc123def456abc123def456abc123def456abcd", nil
}

func (f *fakeGitOpsPusher) Remove(ctx context.Context, opts deploycontracts.GitOpsRemoveOpts) (string, error) {
	if f.commitSHA != "" {
		return f.commitSHA, nil
	}
	return "abc123def456abc123def456abc123def456abcd", nil
}

// fakeEnvironmentLocker runs fn with a nil tx, or fails with lockErr.
type fakeEnvironmentLocker struct {
	lockErr error
}

func (f *fakeEnvironmentLocker) WithLock(ctx context.Context, tenant, project, env string, fn func(tx db.DBTX) error) error {
	if f.lockErr != nil {
		return f.lockErr
	}
	return fn(nil)
}

// starterPlan answers the plan of a tenant with no subscription.
type starterPlan struct{}

func (starterPlan) GetTenantPlan(context.Context, string) (string, error) { return "", nil }

// GetLimits answers every plan limit, the 32 MiB body cap among them (#678), as 32.
func (starterPlan) GetLimits(context.Context, string, string) (int, int, error) { return 32, 0, nil }
