// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func weightedService(entries ...map[string]any) *unstructured.Unstructured {
	list := make([]any, 0, len(entries))
	for _, e := range entries {
		list = append(list, e)
	}
	u := desiredObject(gvkTraefikSvcTest, map[string]any{"weighted": map[string]any{"services": list}}).Object
	return u
}

func entry(name string, port, weight int64) map[string]any {
	return map[string]any{"name": name, "port": port, "weight": weight}
}

// Codex on #1074: the read back accepted any two weights adding up to 100 (0/100 where the
// last safe step was 80/20), and never checked ports, namespaces or duplicates.
func TestRecoveredWeightsAreTheBootstrapOrTheStepWeight(t *testing.T) {
	desired := weightedService(entry("web-stable", 80, 100), entry("web-canary", 80, 0))
	cases := []struct {
		name string
		back *unstructured.Unstructured
		ok   bool
	}{
		{"bootstrap 100/0", weightedService(entry("web-stable", 80, 100), entry("web-canary", 80, 0)), true},
		{"the step's 80/20", weightedService(entry("web-stable", 80, 80), entry("web-canary", 80, 20)), true},
		{"all traffic to the canary", weightedService(entry("web-stable", 80, 0), entry("web-canary", 80, 100)), false},
		{"another weight", weightedService(entry("web-stable", 80, 50), entry("web-canary", 80, 50)), false},
		{"weights not adding up", weightedService(entry("web-stable", 80, 90), entry("web-canary", 80, 20)), false},
		{"another port", weightedService(entry("web-stable", 8080, 100), entry("web-canary", 80, 0)), false},
		{"a duplicate", weightedService(entry("web-stable", 80, 50), entry("web-stable", 80, 50)), false},
		{"another service", weightedService(entry("web-stable", 80, 100), entry("web-other", 80, 0)), false},
		{"one service only", weightedService(entry("web-stable", 80, 100)), false},
		{"another namespace", weightedService(map[string]any{"name": "web-stable", "port": int64(80), "weight": int64(100), "namespace": "other"}, entry("web-canary", 80, 0)), false},
	}
	for _, c := range cases {
		_, err := checkWeights(desired, c.back, "web-stable", "web-canary", 20)
		if c.ok && err != nil {
			t.Errorf("%s: refused: %v", c.name, err)
		}
		if !c.ok && !errors.Is(err, ErrRecoveryMismatch) {
			t.Errorf("%s: err = %v, want ErrRecoveryMismatch", c.name, err)
		}
	}
}
