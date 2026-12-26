// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// releaseSnapshotsPolicy is the policy that keeps the copies of the snapshots to the cell
// operator.
const releaseSnapshotsPolicy = "loop-runtime-release-snapshots"

// A restore applies the copy a ReleaseSnapshot holds. Anyone else writing one could make the
// cell apply content the core never confirmed, so only the cell operator creates or updates
// one: not an administrator, not the delivery agent.
func TestOnlyTheCellOperatorWritesAReleaseSnapshot(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()
	ns := c.namespace(t, "shop-production-snapshots", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	snapshot := func(name string) *loopruntimev1.ReleaseSnapshot {
		return &loopruntimev1.ReleaseSnapshot{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: name, Labels: map[string]string{
				"runtime.getloopscale.com/tenant-id":       tenantA.TenantID,
				"runtime.getloopscale.com/project-id":      tenantA.ProjectID,
				"runtime.getloopscale.com/environment-uid": tenantA.EnvironmentUID,
			}},
			Spec: loopruntimev1.ReleaseSnapshotSpec{EnvironmentUID: tenantA.EnvironmentUID, Revision: 1, Snapshot: []byte("snapshot")},
		}
	}
	const refusal = "Only the cell operator writes a release snapshot."
	c.awaitRefusal(t, "the release snapshot policy", func() error {
		return c.admin.Create(ctx, snapshot("probe"), client.DryRunAll)
	}, releaseSnapshotsPolicy, refusal)

	expectPolicy(t, "an administrator creates a release snapshot", c.admin.Create(ctx, snapshot("admin")), releaseSnapshotsPolicy, refusal)
	if err := c.agent.Create(ctx, snapshot("agent")); classify(err).cause == "allowed" {
		t.Errorf("the delivery agent created a release snapshot, want a refusal")
	}

	written := snapshot("release-snapshot-a")
	if err := c.operator.Create(ctx, written); err != nil {
		t.Fatalf("the cell operator creates a release snapshot: %v", err)
	}
	changed := written.DeepCopy()
	changed.Spec.Revision, changed.Spec.Snapshot = 2, []byte("another snapshot")
	expectPolicy(t, "an administrator updates the cell operator's release snapshot", c.admin.Update(ctx, changed), releaseSnapshotsPolicy, refusal)
	if err := c.operator.Update(ctx, changed); err != nil {
		t.Errorf("the cell operator updates its release snapshot: %v", err)
	}
}
