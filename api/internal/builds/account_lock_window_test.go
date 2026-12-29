// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds_test

import (
	"context"
	"strings"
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
		RegistryURL:    testRegistryURL,
		BuildRegistry:  allowingBuildRegistry{},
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

// orderedBuildStore records when the build row is inserted. In production the insert
// resolves builds.project_ref from the project row of the build's name.
type orderedBuildStore struct {
	*fakeBuildStoreOrch
	steps *submitSteps
}

func (s orderedBuildStore) Create(ctx context.Context, tx db.DBTX, build *db.Build) error {
	s.steps.order = append(s.steps.order, "create build")
	return s.fakeBuildStoreOrch.Create(ctx, tx, build)
}

// The build row takes its project id from the project row of its name when it is inserted,
// and that id names the repositories the build pushes to. The first build of a new project
// must therefore find the row already ensured, or it is recorded with no project and cannot
// name a repository. The signed image check still comes first (#1424).
func TestSubmitBuildEnsuresTheProjectBeforeItRecordsTheBuild(t *testing.T) {
	f := newOrchestratorFakes()
	steps := &submitSteps{}
	orch := builds.NewBuildOrchestrator(builds.BuildOrchestratorDeps{
		RegistryURL:    testRegistryURL,
		BuildRegistry:  allowingBuildRegistry{},
		Sources:        f.sources,
		BuildStore:     orderedBuildStore{fakeBuildStoreOrch: f.buildStore, steps: steps},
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

	want := []string{"find signed images", "ensure project", "create build"}
	if strings.Join(steps.order, ", ") != strings.Join(want, ", ") {
		t.Fatalf("submission steps = %v, want %v: the build row must be inserted after its project row is ensured", steps.order, want)
	}
}
