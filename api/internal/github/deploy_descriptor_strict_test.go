// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package github

import (
	"errors"
	"strings"
	"testing"
)

// A descriptor that names a field the platform does not read, or gives a field a
// value of the wrong type, deployed something other than what the file says
// (#1375): `port: "8080"` rendered the app on port 3000, and `replica` and
// `healthCheck` were dropped. Each is now refused, naming the file and the field.
func TestParseDeployDescriptorFileRefusesWhatItWouldDeployDifferently(t *testing.T) {
	const app = "project: my-app\napps:\n  web:\n    runtime: node\n    start: node server.js\n"
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{"a quoted port", app + "    port: \"8080\"\n", `apps.web.port: expected integer, got string "8080"`},
		{"a misspelled app field", app + "    replica: 3\n", `apps.web.replica: unknown field, did you mean "replicas"?`},
		{"a field in the wrong case", app + "    healthCheck: /ready\n", `apps.web.healthCheck: unknown field, did you mean "healthcheck"?`},
		{"a misspelled top-level key", "project: my-app\naps:\n  web:\n    runtime: node\n    start: node server.js\n", `aps: unknown field, did you mean "apps"?`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, err := ParseDeployDescriptorFile("loopscale.yaml", []byte(tc.content))

			var invalid *InvalidDeployDescriptorError
			if !errors.As(err, &invalid) {
				t.Fatalf("ParseDeployDescriptorFile = (%+v, %v), want *InvalidDeployDescriptorError", d, err)
			}
			if !strings.HasPrefix(invalid.Error(), "loopscale.yaml ") {
				t.Errorf("the refusal %q does not name the file", invalid.Error())
			}
			if !strings.Contains(invalid.Error(), tc.want) {
				t.Errorf("the refusal %q does not say %q", invalid.Error(), tc.want)
			}
		})
	}
}
