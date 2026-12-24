// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds_test

import (
	"context"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/builds"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/release"
)

// submitSteps records the order in which a submission reaches the steps that
// matter for the account lock.
type submitSteps struct{ order []string }

// orderedFinder is a SignedImageFinder that records when it runs. In
// production it asks the tenant registry over the network.
type orderedFinder struct{ steps *submitSteps }

func (f orderedFinder) FindSignedImages(_ context.Context, _ db.DBTX, _, _, _, _ string) (map[string]db.ReusedImage, error) {
	f.steps.order = append(f.steps.order, "find signed images")
	return map[string]db.ReusedImage{"api": signedImage(digestAPI)}, nil
}

// orderedEnsurer is a ProjectEnsurer that records when it runs. In production
// it takes the account's advisory lock, held until the submission commits.
type orderedEnsurer struct{ steps *submitSteps }

func (e orderedEnsurer) EnsureProject(_ context.Context, _ db.DBTX, _, _, _ string) error {
	e.steps.order = append(e.steps.order, "ensure project")
	return nil
}

// EnsureProject may lock the whole account until the submission commits, so a
// submission calls it after its other steps: a slow registry check then holds
// only its own environment, never every deploy of the account (#1424).
func TestSubmitBuildEnsuresTheProjectAfterTheSignedImageCheck(t *testing.T) {
	f := newOrchestratorFakes()
	steps := &submitSteps{}
	orch := builds.NewBuildOrchestrator(builds.BuildOrchestratorDeps{
		Sources:        f.sources,
		BuildStore:     f.buildStore,
		ReleaseStore:   f.releaseStore,
		EnvTargetStore: f.envTargetStore,
		EventStore:     f.eventStore,
		Workflow:       f.workflow,
		Sync:           f.sync,
		Locker:         f.locker,
		GitOps:         f.gitops,
		Delivery: release.NewContainerDeliveryActivator(release.ContainerDeliveryDeps{
			ReleaseStore: f.releaseStore, EnvTargetStore: f.envTargetStore, EventStore: f.eventStore,
			Sync: f.sync, Locker: f.locker, GitOps: f.gitops,
		}),
		ProjectStore: orderedEnsurer{steps: steps},
		SignedImages: orderedFinder{steps: steps},
	})

	if _, err := orch.SubmitBuild(context.Background(), twoAppSubmitReq("abc123")); err != nil {
		t.Fatalf("SubmitBuild: %v", err)
	}

	want := []string{"find signed images", "ensure project"}
	if len(steps.order) != len(want) || steps.order[0] != want[0] || steps.order[1] != want[1] {
		t.Fatalf("submission steps = %v, want %v: the project must be ensured after the signed image check", steps.order, want)
	}
}
