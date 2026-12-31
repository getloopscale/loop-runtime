// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"bytes"
	"context"
	"os"
	"slices"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/manifests"
)

// The edge's index reads, on the worker pool, the snapshot of the latest revision of every
// live delivery environment: an environment registered on cell-1 with its first revision is
// routed by the hosts that revision serves, whichever tenant it belongs to.
func TestTheEdgeIndexReadsTheLatestSnapshotOfEveryDeliveryEnvironment(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	snapshot, err := os.ReadFile("../../internal/manifests/testdata/cell-snapshot/direct-manual.json")
	if err != nil {
		t.Fatal(err)
	}
	env := f.environment(t, doutTenant, "edge-routes", "cell-1")
	first := deliveryRequest(doutTenant, env, "00000000-0000-4000-8000-00000000e001", "edge-routes")
	first.Snapshot = snapshot
	f.recordSettled(t, doutTenant, first)
	f.environment(t, doutOther, "edge-routes-none", "cell-1")

	got, err := f.dispatch.RouteSnapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var found int
	for _, s := range got {
		if s.TenantID == doutOther {
			t.Errorf("an environment with no revision has no snapshot to route: %+v", s)
		}
		if s.TenantID != doutTenant {
			continue
		}
		found++
		if !bytes.Equal(s.Snapshot, snapshot) {
			t.Errorf("snapshot of %s is not its latest revision's", doutTenant)
		}
		hosts, err := manifests.SnapshotRouteHosts(s.Snapshot)
		if err != nil || !slices.Equal(hosts, []string{"tenant-a-shop-api-direct-manual.apps.example.com"}) {
			t.Errorf("hosts = %v (%v)", hosts, err)
		}
	}
	if found != 1 {
		t.Fatalf("%d snapshots of %s, want 1: %+v", found, doutTenant, got)
	}
}

// An environment whose deletion is recorded serves nothing and leaves the edge's index at
// once: its latest revision is the deletion's, whose snapshot is no render, and handing it
// to the index failed the whole listing, so no app of any tenant got a route until the
// cells confirmed the deletion (#2025).
func TestTheEdgeIndexLeavesOutAnEnvironmentWhoseDeletionIsRecorded(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	snapshot, err := os.ReadFile("../../internal/manifests/testdata/cell-snapshot/direct-manual.json")
	if err != nil {
		t.Fatal(err)
	}
	env := f.environment(t, doutTenant, "edge-routes-deleted", "cell-1")
	first := deliveryRequest(doutTenant, env, "00000000-0000-4000-8000-00000000e002", "edge-routes-deleted")
	first.Snapshot = snapshot
	f.recordSettled(t, doutTenant, first)
	f.deleteEnvironment(t, deletionRequest(env, "00000000-0000-4000-8000-00000000e003", "edge-routes-deleted"))

	got, err := f.dispatch.RouteSnapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range got {
		if _, err := manifests.SnapshotRouteHosts(s.Snapshot); err != nil {
			t.Errorf("the index reads a snapshot of tenant %s it cannot route: %v", s.TenantID, err)
		}
	}
}
