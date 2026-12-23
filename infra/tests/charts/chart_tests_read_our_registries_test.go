// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"
)

// ociChartCopies is the GHCR repository chart-mirror.sh share fills with the third-party OCI
// charts pre-prod pins, copied under their source digest (.github/workflows/chart-mirror.yml).
const ociChartCopies = "ghcr.io/getloopscale/charts-by-digest"

// upstreamCharts are the state values the chart tests render with when they turn the mirror
// off: the upstream repositories, except that every OCI chart is read from ociChartCopies.
// `helmfile build` pulls every OCI chart, and a pull of Karpenter's chart from public ECR failed
// the CI gate of a pull request that touched no chart (#1191).
var upstreamCharts = []string{"--state-values-set", "chartMirror=,ociChartCopies=" + ociChartCopies}

// Rendered as the chart tests render them, the helmfiles read no OCI chart from a registry
// outside ours.
func TestChartTestsPullNoChartFromAnUpstreamRegistry(t *testing.T) {
	envs := []struct {
		name  string
		extra []string
	}{
		{"staging", helmfileBuildEnv},
		{"preprod", append(append([]string{}, helmfileBuildEnv...), preprodOutputs...)},
	}
	for _, h := range stagingHelmfiles {
		for _, e := range envs {
			for _, r := range builtRepositoriesWith(t, e.extra, h, e.name, upstreamCharts...) {
				if r.OCI && !strings.HasPrefix(r.URL, ourChartRegistry) {
					t.Errorf("%s %s: repository %s is pulled from %s", h, e.name, r.Name, r.URL)
				}
			}
		}
	}
}
