// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package backgroundloops

import (
	"io"
	"log/slog"
	"slices"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
)

// An install without a delivery plane (#1912) runs no build, release, cell or domain loop, and
// still keeps the tables every install writes bounded: idempotency keys, the event journal and
// the audit log.
func TestBuildHousekeeping_RunsTheLoopsThatNeedNoCell(t *testing.T) {
	loops := BuildHousekeeping(Deps{WorkerPool: &db.PgxAdapter{}}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	want := []string{"idempotency-cleaner", "event-pruner", "audit-log-pruner"}
	if got := loopNames(loops); !slices.Equal(got, want) {
		t.Fatalf("housekeeping loops = %v, want %v", got, want)
	}
}

// The full graph runs the same housekeeping loops, so the two lists cannot drift apart.
func TestBuild_IncludesEveryHousekeepingLoop(t *testing.T) {
	all := loopNames(buildWith(t, Deps{}))
	for _, name := range loopNames(BuildHousekeeping(Deps{WorkerPool: &db.PgxAdapter{}}, slog.New(slog.NewTextHandler(io.Discard, nil)))) {
		if !slices.Contains(all, name) {
			t.Errorf("Build does not run the housekeeping loop %s", name)
		}
	}
}
