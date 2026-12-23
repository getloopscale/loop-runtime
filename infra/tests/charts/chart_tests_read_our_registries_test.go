// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"slices"
	"strings"
	"testing"
)

// ociChartCopies is the GHCR repository chart-mirror.sh share fills with the third-party OCI
// charts pre-prod pins, copied under their source digest (.github/workflows/chart-mirror.yml).
const ociChartCopies = "ghcr.io/getloopscale/charts-by-digest"

// upstreamCharts turns the chart mirror off, for a render that must not depend on it: the
// upstream repositories, with every OCI chart read from ociChartCopies, which
// helmfileRunResult sets for every render.
var upstreamCharts = []string{"--state-values-set", "chartMirror="}

// Rendered as the chart tests render them, in every environment and with the chart mirror off,
// the helmfiles read no OCI chart from a registry outside ours. `helmfile build` pulls every OCI
// chart, and a pull of Karpenter's chart from public ECR failed the CI gate of a pull request
// that touched no chart (#1191).
func TestChartTestsPullNoChartFromAnUpstreamRegistry(t *testing.T) {
	extra := slices.Concat(helmfileBuildEnv, preprodOutputs)
	for _, h := range stagingHelmfiles {
		for _, env := range helmfileEnvironments(t) {
			for _, r := range builtRepositoriesWith(t, extra, h, env, upstreamCharts...) {
				if r.OCI && !strings.HasPrefix(r.URL, ourChartRegistry) {
					t.Errorf("%s %s: repository %s is pulled from %s", h, env, r.Name, r.URL)
				}
			}
		}
	}
}
