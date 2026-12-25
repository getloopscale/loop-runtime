// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The edge sends a platform host to the cell the snapshot was delivered to. The hosts are
// those of the IngressRoutes under a routes root; a custom domain's hang from its own root,
// and the edge learns those from the domain store, which knows whether each is active.
func TestSnapshotRouteHostsAreThePlatformHostsOfItsRoutes(t *testing.T) {
	for modality, want := range map[string][]string{
		"direct-manual":        {"tenant-a-shop-api-direct-manual.apps.example.com"},
		"direct-autoscaled":    {"tenant-a-shop-api-direct-auto.apps.example.com"},
		"direct-scale-to-zero": {"tenant-a-shop-api-direct-zero.apps.example.com"},
		"worker-autoscaled":    nil,
	} {
		b, err := os.ReadFile(filepath.Join(cellSnapshotDir, modality+".json"))
		if err != nil {
			t.Fatal(err)
		}
		got, err := SnapshotRouteHosts(b)
		if err != nil {
			t.Fatalf("%s: %v", modality, err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: hosts = %v, want %v", modality, got, want)
		}
	}
}

// A snapshot the edge cannot read routes nothing, loudly: a version it does not know may
// carry its hosts elsewhere.
func TestSnapshotRouteHostsRefusesWhatIsNotASnapshotItKnows(t *testing.T) {
	for name, b := range map[string]string{
		"not JSON":      "{",
		"newer version": `{"schemaVersion":2,"roots":[],"objects":[]}`,
	} {
		if hosts, err := SnapshotRouteHosts([]byte(b)); err == nil {
			t.Errorf("%s: hosts %v and no error", name, hosts)
		}
	}
}
