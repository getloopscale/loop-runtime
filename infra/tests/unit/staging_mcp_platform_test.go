// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"strings"
	"testing"
)

// The platform MCP server is the way an agent operates LoopScale (#390). Every deploy signs
// in as an MCP client would, publishes an app through the tools, and checks the refusals
// that keep one team's token out of another team's projects.
func TestStagingValidateSelectsTheMCPPlatformJourney(t *testing.T) {
	script, _ := validateScript(t)
	journeys := regexp.MustCompile(`(?m)^JOURNEYS="\$\{VALIDATE_JOURNEYS:-([^}]*)\}"`).FindStringSubmatch(script)
	if journeys == nil {
		t.Fatal("infra/staging/validate.sh declares no default JOURNEYS")
	}
	selected := false
	for _, label := range strings.Split(journeys[1], "||") {
		if strings.TrimSpace(label) == "mcp-platform" {
			selected = true
		}
	}
	if !selected {
		t.Errorf("JOURNEYS is %q: it does not select mcp-platform", journeys[1])
	}
	if !regexp.MustCompile(`(?m)^#   mcp-platform: `).MatchString(script) {
		t.Error("validate.sh does not describe the mcp-platform journey in its list of journeys")
	}
	if !regexp.MustCompile(`(?m)^export LOOP_RUNTIME_DOGFOOD_MCP_URL=`).MatchString(script) {
		t.Error("validate.sh does not tell the journey where the MCP server is (LOOP_RUNTIME_DOGFOOD_MCP_URL)")
	}

	spec := readRepoFile(t, "infra", "tests", "livetest", "dogfood", "journey_mcp_platform_live_test.go")
	if !strings.Contains(spec, "//go:build live") {
		t.Error("journey_mcp_platform_live_test.go is not gated by the live build tag")
	}
	if !regexp.MustCompile(`Label\([^)]*"mcp-platform"`).MatchString(spec) {
		t.Error("journey_mcp_platform_live_test.go carries no mcp-platform label")
	}
	if regexp.MustCompile(`\bSkip\(`).MatchString(spec) {
		t.Error("the mcp-platform journey calls Skip: a step that cannot run must fail, not pass as skipped")
	}
	// 16 of the acceptance plan, and the refused registration update (getloopscale/loop-console#839).
	if n := len(regexp.MustCompile(`(?m)^\s*It\("`).FindAllString(spec, -1)); n != 17 {
		t.Errorf("the mcp-platform journey has %d specs, want 17", n)
	}
	for _, tool := range []string{`"deploy_from_source"`, `"get_build"`, `"get_runtime_logs"`, `"scale"`, `"set_secret"`, `"list_secrets"`, `"list_audit_events"`, `"delete_project"`, `"create_sandbox"`, `"run_command"`, `"write_file"`, `"read_file"`, `"delete_sandbox"`, `"publish_artifact"`, `"delete_artifact"`} {
		if !strings.Contains(spec, tool) {
			t.Errorf("the mcp-platform journey never calls %s", tool)
		}
	}
}
