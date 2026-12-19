// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import "fmt"

// SandboxDriverEnv names the driver the environment's sandbox service runs: "container" on
// staging (infra/staging/sandbox/compose.yaml), "firecracker" on preprod, where each sandbox
// is a microVM on cell-0's KVM node (infra/helmfile/values/preprod/loopsandbox.yaml.gotmpl).
const SandboxDriverEnv = "LOOP_RUNTIME_DOGFOOD_SANDBOX_DRIVER"

// sandboxCapabilitiesFor is what GET /v1/capabilities must report as supported under driver:
// what the sandbox journey and the console's sandbox screens use. Both drivers serve the same
// set today; a driver that stops serving one fails the journey here, by name.
func sandboxCapabilitiesFor(driver string) ([]string, error) {
	switch driver {
	case "container", "firecracker":
		return []string{"exec", "files", "sessions", "pty", "network", "pause"}, nil
	}
	return nil, fmt.Errorf("%s is %q: it must be container or firecracker", SandboxDriverEnv, driver)
}
