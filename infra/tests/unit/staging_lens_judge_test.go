// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"strings"
	"testing"
)

// Staging gives looptrace a model provider, and every deploy proves the copilot and experiment
// runs answer through it. The journey makes two model calls, so its size is part of the
// contract: one Ask and one experiment run, on a dataset of one trace.
func TestStagingValidateSelectsTheLensJudgeJourney(t *testing.T) {
	script, _ := validateScript(t)
	journeys := regexp.MustCompile(`(?m)^JOURNEYS="\$\{VALIDATE_JOURNEYS:-([^}]*)\}"`).FindStringSubmatch(script)
	if journeys == nil {
		t.Fatal("infra/validate/validate.sh declares no default JOURNEYS")
	}
	selected := false
	for _, label := range strings.Split(journeys[1], "||") {
		if strings.TrimSpace(label) == "lens-judge" {
			selected = true
		}
	}
	if !selected {
		t.Errorf("JOURNEYS is %q: it does not select lens-judge, so no deploy proves Ask and experiment runs reach the provider", journeys[1])
	}

	spec := readRepoFile(t, "infra", "tests", "livetest", "dogfood", "journey_lens_judge_live_test.go")
	if !regexp.MustCompile(`Label\([^)]*"lens-judge"`).MatchString(spec) {
		t.Error("journey_lens_judge_live_test.go carries no lens-judge label")
	}
	if regexp.MustCompile(`\bSkip\(`).MatchString(spec) {
		t.Error("the lens-judge journey calls Skip: a step that cannot run must fail, not pass as skipped")
	}
	if n := strings.Count(spec, `/ask"`); n != 1 {
		t.Errorf("the journey asks the copilot %d times; each call is paid on every deploy, keep it to one", n)
	}
	if n := strings.Count(spec, `"/experiment-runs"`); n != 1 {
		t.Errorf("the journey starts %d experiment runs; keep it to one", n)
	}
}
