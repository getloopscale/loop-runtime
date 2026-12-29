// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cishards

import (
	"slices"
	"testing"
)

// The split puts the longest test first into the lightest shard, takes a measured time over
// the previous list's, and gives a test with neither NewTestSeconds.
func TestTheSplitBalancesTheMeasuredTimes(t *testing.T) {
	tests := []string{"TestA", "TestB", "TestC", "TestD", "TestNew"}
	previous := map[string]float64{"TestA": 1, "TestD": 4}
	measured := map[string]float64{"TestA": 9, "TestB": 5, "TestC": 4}
	entries, load := Split(tests, previous, measured, 2)

	shardOf := map[string]int{}
	seconds := map[string]float64{}
	for _, e := range entries {
		shardOf[e.Test], seconds[e.Test] = e.Shard, e.Seconds
	}
	if seconds["TestA"] != 9 || seconds["TestD"] != 4 || seconds["TestNew"] != NewTestSeconds {
		t.Errorf("times %v, want TestA measured at 9, TestD 4 from the list and TestNew %v", seconds, NewTestSeconds)
	}
	// 9 to shard 0, 5 and 4 to shard 1, which then ties at 9: the tie goes to shard 0 (4),
	// and the last second to shard 1.
	if want := []float64{13, 10}; !slices.Equal(load, want) {
		t.Errorf("load %v, want %v (entries %+v)", load, want, entries)
	}
	if shardOf["TestA"] == shardOf["TestB"] {
		t.Errorf("the two longest tests share shard %d", shardOf["TestA"])
	}
}
