// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import "testing"

// Where loop-edge serves custom domains, the API is told so, and the cells stop asking for
// a certificate for the customer's name, which resolves to the edge and could never be
// issued there (#991). The other environments keep the cell's certificates.
func TestTheAPIKnowsWhereCustomDomainTLSEnds(t *testing.T) {
	cases := []struct {
		env     string
		outputs []string
		want    string
	}{
		{"preprod", preprodOutputs, "edge"},
		{"staging", stagingOutputs, "edge"},
		{"prod", nil, "cell"},
	}
	for _, c := range cases {
		t.Run(c.env, func(t *testing.T) {
			api := helmfileValues(t, "core.helmfile.yaml.gotmpl", c.env, "loop-runtime-api", c.outputs...)
			got := dig(api, "config", "customDomainTLS")
			if c.want == "cell" && got == nil {
				return // the chart's default, cell
			}
			if got != c.want {
				t.Errorf("%s: config.customDomainTLS = %v, want %s", c.env, got, c.want)
			}
		})
	}
}
