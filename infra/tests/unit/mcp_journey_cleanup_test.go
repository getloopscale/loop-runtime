// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"testing"
)

// Ginkgo runs AfterAll, which cancels the mcp-platform journey's context, before the
// DeferCleanup of the ordered container's last spec. A cleanup on that context failed spec 16
// on staging at d4dbbf3 although its body passed, so cleanups take a context of their own.
func TestMCPJourneyCleanupsDoNotUseTheJourneyContext(t *testing.T) {
	journey := readRepoFile(t, "infra", "tests", "livetest", "dogfood", "journey_mcp_platform_live_test.go")
	if bad := regexp.MustCompile(`DeferCleanup\(func\(\) \{[^}]*\(ctx,`).FindAllString(journey, -1); len(bad) > 0 {
		t.Errorf("DeferCleanup calls on the journey's context: %q", bad)
	}
}
