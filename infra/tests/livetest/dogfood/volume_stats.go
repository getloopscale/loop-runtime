// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"fmt"
	"maps"
	"strings"

	"github.com/getloopscale/loop-runtime/infra/tests/livetest/alertsignals"
)

// VolumeStatsEnv says whether the environment's kubelets measure its volumes: "exported" for
// CSI volumes such as EBS, "absent" for staging's local-path ones.
const VolumeStatsEnv = "LOOP_RUNTIME_DOGFOOD_VOLUME_STATS"

// unseenWithVolumeStats is unseen for an environment with that value of VolumeStatsEnv: where
// the kubelet measures volumes, a missing volume series is a fault and is excused no more.
func unseenWithVolumeStats(unseen map[string]alertsignals.Unseen, volumeStats string) (map[string]alertsignals.Unseen, error) {
	switch volumeStats {
	case "absent":
		return unseen, nil
	case "exported":
		kept := maps.Clone(unseen)
		maps.DeleteFunc(kept, func(selector string, _ alertsignals.Unseen) bool {
			return strings.HasPrefix(selector, "kubelet_volume_stats_")
		})
		return kept, nil
	}
	return nil, fmt.Errorf("%s is %q: it must be exported or absent", VolumeStatsEnv, volumeStats)
}
