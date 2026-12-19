// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"slices"
	"testing"
)

func TestEachSandboxDriverNeedsWhatTheJourneyUses(t *testing.T) {
	journey := []string{"exec", "files", "sessions", "pty", "network", "pause"}
	for _, driver := range []string{"container", "firecracker"} {
		got, err := sandboxCapabilitiesFor(driver)
		if err != nil {
			t.Fatalf("%s: %v", driver, err)
		}
		for _, name := range journey {
			if !slices.Contains(got, name) {
				t.Errorf("%s: the journey uses %s and does not check it is supported", driver, name)
			}
		}
	}
	for _, driver := range []string{"", "fake", "docker"} {
		if _, err := sandboxCapabilitiesFor(driver); err == nil {
			t.Errorf("an environment whose sandbox driver is %q was accepted", driver)
		}
	}
}
