// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"strings"
	"testing"
)

// Staging runs loopmem, and loop-console serves it to customers on /v1/memory. Only a call
// with a key shows the console, its loopmem credential and loopmem's model provider agree, so
// every deploy writes, recalls, reflects, lists and forgets one memory. A reflect is a paid
// model call, so the journey makes exactly one.
func TestStagingValidateSelectsTheMemoryEdgeJourney(t *testing.T) {
	script, _ := validateScript(t)
	journeys := regexp.MustCompile(`(?m)^JOURNEYS="\$\{VALIDATE_JOURNEYS:-([^}]*)\}"`).FindStringSubmatch(script)
	if journeys == nil {
		t.Fatal("infra/validate/validate.sh declares no default JOURNEYS")
	}
	selected := false
	for _, label := range strings.Split(journeys[1], "||") {
		if strings.TrimSpace(label) == "memory-edge" {
			selected = true
		}
	}
	if !selected {
		t.Errorf("JOURNEYS is %q: it does not select memory-edge, so no deploy proves a memory is written, recalled and consolidated", journeys[1])
	}
	if !regexp.MustCompile(`(?m)^#   memory-edge: `).MatchString(script) {
		t.Error("validate.sh does not describe the memory-edge journey in its list of journeys")
	}

	spec := readRepoFile(t, "infra", "tests", "livetest", "dogfood", "journey_memory_edge_live_test.go")
	if !strings.Contains(spec, "//go:build live") {
		t.Error("journey_memory_edge_live_test.go is not gated by the live build tag")
	}
	if !regexp.MustCompile(`Label\([^)]*"memory-edge"`).MatchString(spec) {
		t.Error("journey_memory_edge_live_test.go carries no memory-edge label")
	}
	if regexp.MustCompile(`\bSkip\(`).MatchString(spec) {
		t.Error("the memory-edge journey calls Skip: a step that cannot run must fail, not pass as skipped")
	}
	for _, route := range []string{`"/remember"`, `"/recall"`, `"/reflect"`, `"/list`, `"/forget/"`} {
		if !strings.Contains(spec, route) {
			t.Errorf("the memory-edge journey never calls %s", route)
		}
	}
	if n := strings.Count(spec, `"/reflect"`); n != 1 {
		t.Errorf("the journey reflects %d times; each reflect is a paid model call on every deploy, keep it to one", n)
	}
}
