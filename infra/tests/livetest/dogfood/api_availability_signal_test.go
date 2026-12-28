// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/infra/tests/livetest/alertsignals"
)

// The API starts the series of a 5xx status at its first 5xx. On a platform that answered none
// in the journey's lookback, the availability alert must still count as having a signal, as
// long as the API exports its request counter at all (#1059).
func TestTheAPIAvailabilityAlertHasASignalBeforeTheFirst5xx(t *testing.T) {
	rulesDir := filepath.Join(t.TempDir(), "rules")
	if out, err := exec.Command("python3", "-I", "../../../staging/metrics-store/render_rules.py", rulesDir).CombinedOutput(); err != nil {
		t.Fatalf("render the rules: %v\n%s", err, out)
	}
	rules, err := alertsignals.Load(rulesDir)
	if err != nil {
		t.Fatal(err)
	}
	unseen, err := withFirstEventCounters(map[string]alertsignals.Unseen{})
	if err != nil {
		t.Fatal(err)
	}
	// Everything is exported except the API's 5xx series: no request failed yet.
	noServerErrorYet := func(_ context.Context, promql string) (int, error) {
		if strings.Contains(promql, `loop_runtime_api_requests_total{status=~"5.."}`) {
			return 0, nil
		}
		return 1, nil
	}
	absent, _, _, err := alertsignals.Find(context.Background(), rules, noServerErrorYet, unseen)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range absent {
		if a.Alert == "LoopRuntimeAPIAvailabilityBudgetBurn" {
			t.Errorf("reported without a signal before the API answered any 5xx: %s", a)
		}
	}

	// The family itself still has to be there: an API that exports nothing is a lost signal.
	nothingFromTheAPI := func(_ context.Context, promql string) (int, error) {
		if strings.Contains(promql, "loop_runtime_api_requests_total") {
			return 0, nil
		}
		return 1, nil
	}
	absent, _, _, err = alertsignals.Find(context.Background(), rules, nothingFromTheAPI, unseen)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range absent {
		found = found || a.Alert == "LoopRuntimeAPIAvailabilityBudgetBurn"
	}
	if !found {
		t.Error("the availability alert passed with no API request counter at all")
	}
}
