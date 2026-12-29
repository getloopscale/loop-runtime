// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"strconv"
	"testing"
)

var canaryPausePercentValue = regexp.MustCompile(`(?m)^\s+loopRuntimeCanaryPausePercent:\s*"?([^"\s]*)"?\s*$`)

// canaryPausePercentsIn returns every loopRuntimeCanaryPausePercent a values file sets.
func canaryPausePercentsIn(t *testing.T, parts ...string) []string {
	t.Helper()
	var found []string
	for _, m := range canaryPausePercentValue.FindAllStringSubmatch(readRepoFile(t, parts...), -1) {
		found = append(found, m[1])
	}
	return found
}

// Production and preprod run the canary pauses the plans declare: the chart's default is 100
// and neither environment's values change it. Preprod is where the validate proves the real
// pauses, so it must not drift from production either.
func TestProductionAndPreprodKeepTheFullCanaryPauses(t *testing.T) {
	if got := canaryPausePercentsIn(t, "charts", "loop-runtime-api", "values.yaml"); len(got) != 1 || got[0] != "100" {
		t.Fatalf("the loop-runtime-api chart sets loopRuntimeCanaryPausePercent to %v, want one value of 100", got)
	}
	if !regexp.MustCompile(`(?m)^\s+LOOP_RUNTIME_CANARY_PAUSE_PERCENT: \{\{ \.Values\.config\.loopRuntimeCanaryPausePercent \| quote \}\}$`).
		MatchString(readRepoFile(t, "charts", "loop-runtime-api", "templates", "configmap.yaml")) {
		t.Fatal("the loop-runtime-api ConfigMap does not pass config.loopRuntimeCanaryPausePercent to LOOP_RUNTIME_CANARY_PAUSE_PERCENT")
	}
	for _, env := range []string{"prod", "preprod"} {
		for _, got := range canaryPausePercentsIn(t, "infra", "helmfile", "values", env, "loop-runtime-api.yaml.gotmpl") {
			if got != "100" {
				t.Errorf("values/%s/loop-runtime-api.yaml.gotmpl sets loopRuntimeCanaryPausePercent to %q, want the chart's 100", env, got)
			}
		}
	}
}

// Staging shortens the pauses, and to a whole percentage the API accepts.
func TestStagingShortensTheCanaryPauses(t *testing.T) {
	got := canaryPausePercentsIn(t, "infra", "helmfile", "values", "staging", "loop-runtime-api.yaml.gotmpl")
	if len(got) != 1 {
		t.Fatalf("values/staging/loop-runtime-api.yaml.gotmpl sets loopRuntimeCanaryPausePercent %d times, want once", len(got))
	}
	percent, err := strconv.Atoi(got[0])
	if err != nil || percent < 1 || percent >= 100 {
		t.Errorf("staging sets loopRuntimeCanaryPausePercent to %q, want a whole number from 1 to 99", got[0])
	}
}
