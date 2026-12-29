// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// A release whose snapshot holds a canary, which this operator does not run, stalls before
// any effect (formal/delivery/OperatorUpgrade.tla, CheckRequired). The agent refuses such a
// command; this is the release written before it did. The operator used to apply its other
// units and leave the canary's component Unknown for good.
func TestARevisionAboveTheOperatorLevelStallsBeforeAnyEffect(t *testing.T) {
	canary, err := os.ReadFile(filepath.Join("..", "..", "..", "api", "internal", "manifests", "testdata", "cell-snapshot", "canary-manual.json"))
	if err != nil {
		t.Fatal(err)
	}
	f := effectsFor(t, faults{snapshot: func(string) []byte { return canary }})
	err = f.apply(t)
	stalledWith(t, f, releaseapply.ReasonAboveOperatorLevel)
	if err != nil {
		t.Fatal(err)
	}
	if n := f.objectWrites(); n != 0 {
		t.Fatalf("%d object writes for a revision above the operator's level, want none", n)
	}
}
