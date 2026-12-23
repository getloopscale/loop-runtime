// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds_test

import (
	"fmt"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/builds"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/release"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// immutableRegistry is a tenant repository with immutable tags, as ECR runs them: a tag
// that already names one manifest refuses a push of another, which ECR answers with
// 400 Bad Request on the manifest PUT.
type immutableRegistry map[string]string // image reference with tag -> manifest digest

func (r immutableRegistry) push(ref, digest string) error {
	if held, ok := r[ref]; ok && held != digest {
		return fmt.Errorf("PUT manifest %s: 400 Bad Request: tag is immutable and names %s", ref, held)
	}
	r[ref] = digest
	return nil
}

// A build the reuse decision sends to build again pushes under a tag of its own. The
// registry already holds the tag the code before this change pushed for the commit and
// the tag an earlier build of the commit pushed, and neither image is reusable: the
// first is of another source archive, the second never got an attestation. The new
// build's push must land.
func TestSubmitBuild_ARebuildTheReuseRefusedNeverPushesOverAnExistingTag(t *testing.T) {
	const commit = "29de6b03aff4987b70bafe8ab88b7329050d1806"
	f := newOrchestratorFakes()
	refuseAll := &fakeSignedImageFinder{byCommit: map[string]map[string]db.ReusedImage{}}
	orch := builds.NewBuildOrchestrator(builds.BuildOrchestratorDeps{
		BuildRegistry: allowingBuildRegistry{},
		Sources:       f.sources, BuildStore: f.buildStore, ReleaseStore: f.releaseStore,
		EnvTargetStore: f.envTargetStore, EventStore: f.eventStore, Workflow: f.workflow,
		Sync: f.sync, Locker: f.locker, GitOps: f.gitops,
		Delivery: release.NewContainerDeliveryActivator(release.ContainerDeliveryDeps{
			ReleaseStore: f.releaseStore, EnvTargetStore: f.envTargetStore, EventStore: f.eventStore,
			Sync: f.sync, Locker: f.locker, GitOps: f.gitops,
		}),
		SignedImages: refuseAll,
		RegistryURL:  "registry.test/loop-runtime-tenants",
	})
	req := defaultSubmitReq()
	req.CommitSHA = commit

	registry := immutableRegistry{
		naming.ImageTag("registry.test/loop-runtime-tenants", req.TenantID, fakeProjectRef, "api", commit): "sha256:" + fmt.Sprintf("%064d", 1),
	}

	_, earlier, _ := submitAndBuildWorkflow(t, f, orch, req)
	if err := registry.push(planFor(t, earlier, "api").ImageTag, "sha256:"+fmt.Sprintf("%064d", 2)); err != nil {
		t.Fatalf("the earlier build's push was refused: %v", err)
	}

	f.workflow.submitted = nil
	_, rebuild, dag := submitAndBuildWorkflow(t, f, orch, req)

	assertImageStepsPresent(t, dag, "api")
	if err := registry.push(planFor(t, rebuild, "api").ImageTag, "sha256:"+fmt.Sprintf("%064d", 3)); err != nil {
		t.Errorf("the rebuild's push was refused: %v", err)
	}
}
