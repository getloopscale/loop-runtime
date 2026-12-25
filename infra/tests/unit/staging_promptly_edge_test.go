// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"strings"
	"testing"
)

// loopprompt runs on staging, and every deploy proves a customer reaches it on the app host:
// /v1/promptly/* answered 404 while the service ran (getloopscale/loop-console#314), and only a
// journey through the public route catches a route that is missing again.
func TestStagingValidateSelectsThePromptlyEdgeJourney(t *testing.T) {
	script, _ := validateScript(t)
	journeys := regexp.MustCompile(`(?m)^JOURNEYS="\$\{VALIDATE_JOURNEYS:-([^}]*)\}"`).FindStringSubmatch(script)
	if journeys == nil {
		t.Fatal("infra/validate/validate.sh declares no default JOURNEYS")
	}
	selected := false
	for _, label := range strings.Split(journeys[1], "||") {
		if strings.TrimSpace(label) == "promptly-edge" {
			selected = true
		}
	}
	if !selected {
		t.Errorf("JOURNEYS is %q: it does not select promptly-edge, so no deploy proves /v1/promptly reaches loopprompt", journeys[1])
	}

	spec := readRepoFile(t, "infra", "tests", "livetest", "dogfood", "journey_promptly_edge_live_test.go")
	if !regexp.MustCompile(`Label\([^)]*"promptly-edge"`).MatchString(spec) {
		t.Error("journey_promptly_edge_live_test.go carries no promptly-edge label")
	}
	if regexp.MustCompile(`\bSkip\(`).MatchString(spec) {
		t.Error("the promptly-edge journey calls Skip: a step that cannot run must fail, not pass as skipped")
	}
}

func TestStagingValidateSelectsThePromptlyDiscussionJourney(t *testing.T) {
	script, _ := validateScript(t)
	journeys := regexp.MustCompile(`(?m)^JOURNEYS="\$\{VALIDATE_JOURNEYS:-([^}]*)\}"`).FindStringSubmatch(script)
	if journeys == nil {
		t.Fatal("infra/validate/validate.sh declares no default JOURNEYS")
	}
	selected := false
	for _, label := range strings.Split(journeys[1], "||") {
		if strings.TrimSpace(label) == "promptly-discussion" {
			selected = true
		}
	}
	if !selected {
		t.Errorf("JOURNEYS is %q: it does not select promptly-discussion, so no deploy proves a person can protect a label and sign a comment", journeys[1])
	}

	spec := readRepoFile(t, "infra", "tests", "livetest", "dogfood", "journey_promptly_discussion_live_test.go")
	if !regexp.MustCompile(`Label\([^)]*"promptly-discussion"`).MatchString(spec) {
		t.Error("journey_promptly_discussion_live_test.go carries no promptly-discussion label")
	}
	if regexp.MustCompile(`\bSkip\(`).MatchString(spec) {
		t.Error("the promptly-discussion journey calls Skip: a step that cannot run must fail, not pass as skipped")
	}
}
