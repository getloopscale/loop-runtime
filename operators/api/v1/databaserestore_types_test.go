// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package v1

import "testing"

func TestDatabaseRestoreStatus_IsFinishedOnlyInTerminalPhases(t *testing.T) {
	for phase, want := range map[DatabaseRestorePhase]bool{
		"":                       false,
		DatabaseRestorePending:   false,
		DatabaseRestoreRunning:   false,
		DatabaseRestoreSucceeded: true,
		DatabaseRestoreFailed:    true,
	} {
		if got := (DatabaseRestoreStatus{Phase: phase}).IsFinished(); got != want {
			t.Errorf("phase %q: IsFinished = %v, want %v", phase, got, want)
		}
	}
}

// loopdatabases and the console map these strings to what they tell the customer; the
// restore command writes the same ones (cmd/loop-runtime-ops/restore_subcmd.go).
func TestDatabaseRestoreReasons_AreTheOnesTheRestoreCommandWrites(t *testing.T) {
	got := []string{
		DatabaseRestoreReasonOutsideWindow, DatabaseRestoreReasonNoDatabase, DatabaseRestoreReasonInvalidDatabase,
		DatabaseRestoreReasonInterruptedSwap, DatabaseRestoreReasonFailed,
	}
	want := []string{"outside_window", "no_database", "invalid_database", "interrupted_swap", "failed"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("reason %d = %q, want %q", i, got[i], want[i])
		}
	}
}
