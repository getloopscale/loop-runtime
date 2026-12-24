// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// sampleProjectJourneys read the `sample` project, which the staging GitHub App deploys
// from the fixture repository getloopscale/staging-fixture-app (#414). Until staging had
// that App they were left out of the validate, and most of them were sketches that
// called Skip.
var sampleProjectJourneys = map[string]string{
	"j06": "journey_j06_live_test.go",
	"j08": "journey_j08_live_test.go",
	"j09": "journey_j09_live_test.go",
	"j17": "journey_j17_live_test.go",
	"j19": "journey_j19_live_test.go",
	"j20": "journey_j20_live_test.go",
	"j21": "journey_j21_live_test.go",
	"j23": "journey_j23_live_test.go",
	"j25": "journey_j25_live_test.go",
	// The webhook inbox journey pushes to the fixture and sends deliveries for it (#879).
	"webhook-inbox": "journey_webhook_inbox_live_test.go",
}

func TestStagingValidateSelectsTheSampleProjectJourneys(t *testing.T) {
	journeys := validateJourneys(t)
	for label, file := range sampleProjectJourneys {
		selected := false
		for _, j := range journeys {
			if j == label {
				selected = true
			}
		}
		if !selected {
			t.Errorf("JOURNEYS does not select %s, so no deploy runs it", label)
		}
		spec, err := os.ReadFile(filepath.Join(repoRoot(), "infra/tests/livetest/dogfood", file))
		if err != nil {
			t.Fatalf("no spec for %s: %v", label, err)
		}
		if !regexp.MustCompile(`Label\([^)]*"` + label + `"`).Match(spec) {
			t.Errorf("%s carries no %s label: the filter would select nothing of it", file, label)
		}
		if regexp.MustCompile(`\bSkip\(`).Match(spec) {
			t.Errorf("%s calls Skip: a scenario that cannot run must fail, not pass as skipped", file)
		}
	}
}

// The validation tenant may use the App's installation only once the binding is in the
// database. The product binds it after a GitHub user authorizes the App in a browser,
// which no unattended run can do, so the validate writes the binding itself before the
// journeys, as it writes the plan.
func TestStagingValidateBindsTheFixtureInstallationBeforeTheJourneys(t *testing.T) {
	h := newValidateHarness(t)

	out, err := h.validate(validatedSHA)

	if err != nil {
		t.Fatalf("validate failed: %v\n%s", err, out)
	}
	log := h.log()
	bind, suite := strings.Index(log, "installation bound for the tenant of seeded-token"), strings.Index(log, "jwt=seeded-token")
	if bind < 0 || suite < 0 || bind > suite {
		t.Errorf("the installation step must run with the seeded token and before the suite; log:\n%s", log)
	}
}

func TestStagingValidateReportsFailureWhenTheInstallationCannotBeBound(t *testing.T) {
	h := newValidateHarness(t)
	h.bindExit = "1"

	out, err := h.validate(validatedSHA)

	if err == nil {
		t.Fatalf("a failed installation step exited 0\n%s", out)
	}
	if got := strings.Join(h.validateStatuses(), ","); got != "staging/validate=pending,staging/validate=failure" {
		t.Errorf("statuses %s, want pending then failure", got)
	}
	if strings.Contains(h.log(), "jwt=seeded-token") {
		t.Errorf("the suite ran without the fixture installation bound; log:\n%s", h.log())
	}
}

// The webhook inbox journey signs its deliveries with the App's webhook secret, which it
// reads from the App's file (#879).
func TestStagingValidateGivesTheSuiteTheGitHubAppFile(t *testing.T) {
	script, err := os.ReadFile(filepath.Join(repoRoot(), "infra/validate/validate.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^export LOOP_RUNTIME_DOGFOOD_GITHUB_APP_FILE="\$GITHUB_APP_FILE"$`).Match(script) {
		t.Error("validate.sh does not export LOOP_RUNTIME_DOGFOOD_GITHUB_APP_FILE as the environment's GITHUB_APP_FILE")
	}
}
