// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package validation

import "fmt"

// maxHealthPathLength bounds the probe path the API stores and renders.
const maxHealthPathLength = 512

// ValidateHealthPath checks the services.json `healthcheck` of an app: the
// HTTP path the kubelet requests for the startup, readiness and liveness
// probes (#404).
//
// Rules:
//   - Empty string is valid: the renderer probes /health.
//   - Must start with "/" (the services.json schema's pattern).
//   - Only visible ASCII (0x21 to 0x7E): a space or control byte would make
//     the probe request something other than what the manifest declares.
//   - Max 512 characters.
func ValidateHealthPath(path string) error {
	if path == "" {
		return nil
	}
	if len(path) > maxHealthPathLength {
		return fmt.Errorf("healthcheck too long (%d chars, max %d)", len(path), maxHealthPathLength)
	}
	if path[0] != '/' {
		return fmt.Errorf("healthcheck must be an HTTP path starting with '/', got %q", path)
	}
	for i := 0; i < len(path); i++ {
		if c := path[i]; c < 0x21 || c > 0x7e {
			return fmt.Errorf("healthcheck must contain only visible ASCII characters, got %q", path)
		}
	}
	return nil
}
