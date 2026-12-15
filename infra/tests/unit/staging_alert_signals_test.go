// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Each validation asks the metrics store for every series a critical alert reads (#552).
func TestStagingValidateChecksThatCriticalAlertsHaveASignal(t *testing.T) {
	script, _ := validateScript(t)
	journeys := regexp.MustCompile(`(?m)^JOURNEYS="\$\{VALIDATE_JOURNEYS:-([^}]*)\}"`).FindStringSubmatch(script)
	if journeys == nil {
		t.Fatal("infra/staging/validate.sh declares no default JOURNEYS")
	}
	if !slices.Contains(strings.Split(journeys[1], " || "), "alert-signals") {
		t.Errorf("JOURNEYS is %q: it does not select alert-signals", journeys[1])
	}
	if !regexp.MustCompile(`(?m)^export LOOP_RUNTIME_DOGFOOD_METRICS_STORE_URL=`).MatchString(script) {
		t.Error("validate.sh does not tell the journey where the metrics store is")
	}
}
