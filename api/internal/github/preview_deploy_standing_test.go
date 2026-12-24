// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package github

import (
	"context"
	"errors"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/billing/standing"
)

type previewStanding struct {
	state standing.State
	err   error
}

func (s previewStanding) AccountStanding(context.Context, string) (standing.Standing, error) {
	return standing.Standing{State: s.state, Plan: "pro"}, s.err
}

// A PR of a suspended Account builds no preview, as the preview route refuses it (#1388);
// closing a PR still tears its preview down.
func TestPreviewDeployer_SuspendedAccountBuildsNoPreview(t *testing.T) {
	svc := &fakePreviewSvc{}
	repos := &fakeRepoLookup{repos: newConnectedRepo("acme/api", "tn-1", "api", true)}
	d := NewPreviewDeployer(svc, repos, nil).WithStanding(previewStanding{state: standing.Suspended})

	if err := d.HandlePR(context.Background(), newPREvent("opened", 42, "feat/x", "deadbeef1234", "acme/api")); err != nil {
		t.Fatalf("unexpected: %v", err)
	}
	if len(svc.createCalls) != 0 {
		t.Fatalf("a suspended account built %d previews, want none", len(svc.createCalls))
	}
	if err := d.HandlePR(context.Background(), newPREvent("closed", 42, "feat/x", "deadbeef1234", "acme/api")); err != nil {
		t.Fatalf("unexpected: %v", err)
	}
	if len(svc.deleteCalls) != 1 {
		t.Fatalf("closing the PR of a suspended account deleted %d previews, want 1", len(svc.deleteCalls))
	}
}

// An Account in its grace period still gets its previews; an unreadable standing is an
// error, never a build.
func TestPreviewDeployer_StandingDecidesTheBuild(t *testing.T) {
	for name, c := range map[string]struct {
		standing previewStanding
		creates  int
		fails    bool
	}{
		"grace":      {standing: previewStanding{state: standing.Grace}, creates: 1},
		"unreadable": {standing: previewStanding{err: errors.New("connection refused")}, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			svc := &fakePreviewSvc{}
			repos := &fakeRepoLookup{repos: newConnectedRepo("acme/api", "tn-1", "api", true)}
			d := NewPreviewDeployer(svc, repos, nil).WithStanding(c.standing)

			err := d.HandlePR(context.Background(), newPREvent("opened", 42, "feat/x", "deadbeef1234", "acme/api"))
			if (err != nil) != c.fails || len(svc.createCalls) != c.creates {
				t.Fatalf("error %v, %d previews; want failure=%t and %d previews", err, len(svc.createCalls), c.fails, c.creates)
			}
		})
	}
}
