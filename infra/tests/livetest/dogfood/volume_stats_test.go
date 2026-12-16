// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"testing"

	"github.com/getloopscale/loop-runtime/infra/tests/livetest/alertsignals"
)

func TestAMissingVolumeSeriesIsExcusedOnlyWhereNothingMeasuresVolumes(t *testing.T) {
	const volume, other = `kubelet_volume_stats_used_bytes{namespace="x"}`, `loop_runtime_rollbacks_total`
	unseen := map[string]alertsignals.Unseen{volume: {Reason: "local-path"}, other: {Reason: "no rollback yet"}}
	for stats, excused := range map[string]bool{"absent": true, "exported": false} {
		got, err := unseenWithVolumeStats(unseen, stats)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := got[volume]; ok != excused {
			t.Errorf("volume stats %s: the volume series is excused = %v, want %v", stats, ok, excused)
		}
		if _, ok := got[other]; !ok {
			t.Errorf("volume stats %s: %s lost its excuse", stats, other)
		}
	}
	if len(unseen) != 2 {
		t.Error("the list itself changed")
	}
	if _, err := unseenWithVolumeStats(unseen, ""); err == nil {
		t.Error("an environment that does not say whether volumes are measured was accepted")
	}
}
