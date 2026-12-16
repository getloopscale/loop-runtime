// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package securitycontext

import (
	"testing"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

func TestAnEnforcedAuditFailsOnAnUnexemptedChart(t *testing.T) {
	if got := (Outcome{Gated: true, Violations: []string{"x"}}).Verdict(); got != verdict.Fail {
		t.Fatalf("Verdict() = %v, want FAIL", got)
	}
	if got := (Outcome{Gated: true, Pass: true}).Verdict(); got != verdict.Pass {
		t.Fatalf("Verdict() = %v, want PASS", got)
	}
}

func TestAReportRunNeverFails(t *testing.T) {
	if got := (Outcome{Violations: []string{"x"}}).Verdict(); got != verdict.Pass {
		t.Fatalf("Verdict() = %v, want PASS", got)
	}
}

// #503: Check never carried Config.Gate into the Outcome, so an enforced run
// reported PASS while it listed a NON-CONFORMANT chart.
func TestAnEnforcedCheckFailsOnANonConformantChartThatIsNotListed(t *testing.T) {
	root := t.TempDir()
	chart(t, root, "bad", map[string]string{
		"templates/deploy.yaml": "kind: Deployment\nspec:\n  template:\n    spec:\n      containers: []\n",
	})
	o, err := Check(Config{Root: root, Gate: true})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if got := o.Verdict(); got != verdict.Fail {
		t.Fatalf("Verdict() = %v, want FAIL for an unlisted NON-CONFORMANT chart", got)
	}
}
