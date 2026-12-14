// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package shellscript

import (
	"testing"
)

func TestEffectfulCLI(t *testing.T) {
	for _, body := range []string{"kubectl get pods", "k3d cluster list", "helmfile sync", "terraform apply", "cosign verify x"} {
		if !EffectfulCLI.MatchString(body) {
			t.Errorf("%q must be effectful", body)
		}
	}
	for _, body := range []string{"grep -r x .", "echo kubectlish", "gh pr list"} {
		if EffectfulCLI.MatchString(body) {
			t.Errorf("%q must not be effectful", body)
		}
	}
}
