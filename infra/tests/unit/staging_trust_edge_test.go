// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"strings"
	"testing"
)

// A customer's agent guards its calls through /v1/trust on the app host (#299). Anonymous probes
// only prove the console refuses; this journey proves a call with a key reaches loopguardrails,
// is blocked, and is recorded, so a route or a forward-auth that stops passing the key fails a deploy.
func TestStagingValidateSelectsTheTrustEdgeJourney(t *testing.T) {
	script, _ := validateScript(t)
	journeys := regexp.MustCompile(`(?m)^JOURNEYS="\$\{VALIDATE_JOURNEYS:-([^}]*)\}"`).FindStringSubmatch(script)
	if journeys == nil {
		t.Fatal("infra/validate/validate.sh declares no default JOURNEYS")
	}
	selected := false
	for _, label := range strings.Split(journeys[1], "||") {
		if strings.TrimSpace(label) == "trust-edge" {
			selected = true
		}
	}
	if !selected {
		t.Errorf("JOURNEYS is %q: it does not select trust-edge, so no deploy proves a keyed call through /v1/trust reaches loopguardrails", journeys[1])
	}

	spec := readRepoFile(t, "infra", "tests", "livetest", "dogfood", "journey_trust_edge_live_test.go")
	if !regexp.MustCompile(`Label\([^)]*"trust-edge"`).MatchString(spec) {
		t.Error("journey_trust_edge_live_test.go carries no trust-edge label")
	}
	if regexp.MustCompile(`\bSkip\(`).MatchString(spec) {
		t.Error("the trust-edge journey calls Skip: a step that cannot run must fail, not pass as skipped")
	}
}
