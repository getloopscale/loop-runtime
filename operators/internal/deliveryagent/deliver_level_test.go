// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// cellSnapshot is a snapshot the API's renderer writes (api/internal/manifests/testdata).
func cellSnapshot(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "api", "internal", "manifests", "testdata", "cell-snapshot", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// aboveTheOperatorLevel is the reason the agent fails a command whose snapshot holds a
// canary. The reason is what the outbox keeps for the command, so it does not change.
const aboveTheOperatorLevel = "the snapshot requires operator level 2, which runs a canary, and this cell's operator runs level 1"

// An operator below the level a snapshot requires does not act on it (formal/delivery/
// OperatorUpgrade.tla, CheckRequired): the agent fails the command, in either encoding, and
// writes no release, where the cell used to take the canary unit and leave its component
// Unknown for good. A snapshot of a cell that runs no canary is delivered.
func TestAgentFailsASnapshotAboveItsOperatorLevel(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	a := newAgent(t, g, nil)

	plain := e.command(1, 1, cellSnapshot(t, "canary-manual"))
	if got := wantReply(t, roundOn(t, a, g, plain), "fail", plain, aboveTheOperatorLevel); got.fail.Reason != aboveTheOperatorLevel {
		t.Fatalf("fail reason %q, want %q", got.fail.Reason, aboveTheOperatorLevel)
	}

	g = &gateway{}
	a = newAgent(t, g, nil)
	gzipped := e.command(1, 1, cellSnapshot(t, "canary-mixed"))
	encoded, err := cellapi.EncodeSnapshotGzip(gzipped.Snapshot)
	if err != nil {
		t.Fatal(err)
	}
	gzipped.Snapshot, gzipped.SnapshotEncoding = encoded, cellapi.SnapshotEncodingGzip
	wantReply(t, roundOn(t, a, g, gzipped), "fail", gzipped, aboveTheOperatorLevel)
	if r := e.release(t); r != nil {
		t.Fatalf("a release was written for a snapshot above the operator's level: revision %d", r.Spec.Revision)
	}

	g = &gateway{}
	a = newAgent(t, g, nil)
	direct := e.command(1, 1, cellSnapshot(t, "cell-level-mixed"))
	wantAck(t, e, direct, roundOn(t, a, g, direct))
}
