// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package validation

import (
	"strings"
	"testing"
)

func TestValidateHealthPath(t *testing.T) {
	cases := []struct {
		path  string
		valid bool
	}{
		{"", true},
		{"/", true},
		{"/health", true},
		{"/api/ping?deep=1", true},
		{"/" + strings.Repeat("a", 511), true},
		{"/" + strings.Repeat("a", 512), false},
		{"health", false},
		{"http://example.com/health", false},
		{"/he alth", false},
		{"/health\n", false},
		{"/saúde", false},
	}
	for _, tc := range cases {
		err := ValidateHealthPath(tc.path)
		if tc.valid && err != nil {
			t.Errorf("ValidateHealthPath(%q) = %v, want valid", tc.path, err)
		}
		if !tc.valid && err == nil {
			t.Errorf("ValidateHealthPath(%q) = nil, want an error", tc.path)
		}
	}
}
