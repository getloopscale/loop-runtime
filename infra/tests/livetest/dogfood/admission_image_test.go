// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import "testing"

// The admission-limits journey's pod must pass every other admission rule of the cell, so
// that the only reason left to refuse it is the missing limit: its image is named under
// the prefix the cell's registry policy allows.
func TestAllowedImagePrefix_ReadsTheRegistryPolicy(t *testing.T) {
	cases := map[string]string{
		`object.spec.containers.all(c, c.image.startsWith("172.29.0.1:9597/loop-runtime-tenants/"))`: "172.29.0.1:9597/loop-runtime-tenants/",
		`object.spec.containers.all(c, c.image.startsWith('reg.example/t/'))`:                        "reg.example/t/",
		``:                                    "",
		`object.spec.containers.all(c, true)`: "",
	}
	for expression, want := range cases {
		if got := AllowedImagePrefix(expression); got != want {
			t.Errorf("AllowedImagePrefix(%q) = %q, want %q", expression, got, want)
		}
	}
}
