// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"strings"
	"testing"
)

// ApplyDesign's checks run in sixteen groups, chosen by the first pattern of group_of in
// formal/delivery/check.sh that matches. The order matters: the handoff and alternation checks
// and the held checks include progress checks that the progress pattern would take first, and their
// times are what the matrix limits in formal.yml were measured for. Each check is held to the
// group it was measured in, so a reordered case moves no check silently.
func TestEveryApplyDesignCheckRunsInTheGroupItWasMeasuredIn(t *testing.T) {
	named := map[string]string{
		"apply-design-handoff-safety":                        "apply-design-handoff",
		"apply-design-progress-handoff":                      "apply-design-handoff-progress",
		"apply-design-progress-handoff-without-recovery":     "apply-design-handoff-progress-without-recovery",
		"apply-design-recovery-safety":                       "apply-design-recovery",
		"apply-design-scale-alternate-safety":                "apply-design-alternate",
		"apply-design-scale-alternate-traffic-safety":        "apply-design-scale-alternate-traffic",
		"apply-design-scale-objects-safety":                  "apply-design-scale-objects",
		"apply-design-progress-converge":                     "apply-design-converge",
		"apply-design-witness-10":                            "apply-design-converge",
		"apply-design-barrier-safety":                        "apply-design-alternate-traffic",
		"apply-design-scale-safety":                          "apply-design-scale",
		"apply-design-scale-pause-two-safety":                "apply-design-scale-pause-two",
		"apply-design-progress-held-deadline":                "apply-design-held-deadline",
		"apply-design-progress-held-reported":                "apply-design-held-deadline",
		"apply-design-progress-held-unreported":              "apply-design-held-deadline",
		"apply-design-progress-held-converge":                "apply-design-held-converge",
		"apply-design-progress-held-converge-never-released": "apply-design-held-converge",
	}
	groupOf := deliveryChecks(t)
	for config, want := range named {
		if got, ok := groupOf[config]; !ok {
			t.Errorf("check %s is not in the quick profile: update this table with the check that replaced it", config)
		} else if got != want {
			t.Errorf("check %s runs in group %s, want %s", config, got, want)
		}
	}
	checked := 0
	for config, got := range groupOf {
		if !strings.HasPrefix(config, "apply-design-") {
			continue
		}
		checked++
		want, ok := named[config]
		switch {
		case ok:
			continue
		case strings.HasPrefix(config, "apply-design-progress-"):
			want = "apply-design-progress"
		case strings.HasPrefix(config, "apply-design-mutant-"):
			want = "apply-design-mutants"
		default:
			want = "apply-design"
		}
		if got != want {
			t.Errorf("check %s runs in group %s, want %s", config, got, want)
		}
	}
	if checked == 0 {
		t.Fatal("the quick profile has no ApplyDesign check: this test checks nothing")
	}
}
