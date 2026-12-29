// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"encoding/json"
	"strings"
	"testing"
)

// A progressive environment on a cell whose operator runs no canary gets no canary unit:
// an operator below the level a snapshot requires must not act on it, and one that took the
// canary unit left the release Unknown for good. Each server that would have had a canary
// is delivered directly because of the cell, and a server at zero and a worker keep their
// own reasons. Zero is a cell that announced no level, and runs no canary.
func TestACellBelowTheCanaryLevelGetsNoCanary(t *testing.T) {
	for _, level := range []int{0, 1} {
		in := snapshotInputs()["canary-mixed"]
		in.CellOperatorLevel = level
		raw := mustSnapshot(t, in)
		if got, err := SnapshotOperatorLevel(raw); err != nil || got != 1 {
			t.Fatalf("level %d: the snapshot requires operator level %d (%v), want 1", level, got, err)
		}
		var s struct {
			Roots []snapshotRoot `json:"roots"`
		}
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{
			"shop-api-workload":  snapshotDirectCellLevel,
			"shop-web-workload":  snapshotDirectScaleToZero,
			"shop-jobs-workload": snapshotDirectWorker,
		}
		for _, r := range s.Roots {
			if r.Unit == snapshotUnitCanary {
				t.Errorf("level %d: the snapshot holds the canary %s", level, r.Name)
			}
			if r.Unit != snapshotUnitWorkload {
				continue
			}
			if r.Delivery != snapshotDeliveryDirect || r.DirectReason != want[r.Name] {
				t.Errorf("level %d: workload %s is %s for %q, want direct for %q", level, r.Name, r.Delivery, r.DirectReason, want[r.Name])
			}
		}
	}
}

// The cell's level is the snapshot's alone. A GitOps cell renders through Render, where the
// canary is an Argo Rollout, and keeps it whatever level an operator would run.
func TestAGitOpsRenderKeepsItsRolloutWhateverTheOperatorLevel(t *testing.T) {
	in := cellDeliveryModalities()["canary-manual"]
	in.CellOperatorLevel = 0
	docs, err := Render(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(docs, "kind: Rollout") {
		t.Fatalf("a progressive GitOps render holds no Rollout:\n%s", docs)
	}
}
