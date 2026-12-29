// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"strconv"
	"testing"
)

// The shards of TestWorkflowRunGuardsAreEachHeldByATest together run every mutant once, and a
// value that is not i/n with 0 <= i < n is refused instead of running no mutant.
func TestWorkflowRunMutantShardsRunEveryMutantOnce(t *testing.T) {
	for _, count := range []int{1, 2, 3, 4} {
		runs := make([]int, len(workflowRunMutants))
		for index := 0; index < count; index++ {
			value := ""
			if count > 1 {
				value = strconv.Itoa(index) + "/" + strconv.Itoa(count)
			}
			kept, err := workflowRunMutantShard(value)
			if err != nil {
				t.Fatalf("%q: %v", value, err)
			}
			for _, m := range kept {
				runs[m]++
			}
		}
		for m, n := range runs {
			if n != 1 {
				t.Errorf("with %d shards, mutant %s runs %d times, want 1", count, workflowRunMutants[m].Name, n)
			}
		}
	}
	for _, bad := range []string{"3/3", "-1/2", "1", "a/b", "0/0"} {
		if _, err := workflowRunMutantShard(bad); err == nil {
			t.Errorf("MUTATIONTEST_SHARD=%q was accepted", bad)
		}
	}
}
