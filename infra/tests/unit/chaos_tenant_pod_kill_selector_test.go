// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// Chaos test C03 kills tenant app pods. Its PodChaos listed two namespaces of a shape no
// deploy creates, so it killed nothing (#1429). pkg/naming composes tenant namespaces with the
// project and a hash, so the experiment selects pods by the labels the manifests renderer sets
// on every tenant app pod.

package unit

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestRandomTenantPodKillSelectsTenantPodsByLabel(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "tests", "chaos", "manifests", "random-tenant-pod-kill.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var chaos struct {
		Kind string `yaml:"kind"`
		Spec struct {
			Selector struct {
				Namespaces          []string          `yaml:"namespaces"`
				LabelSelectors      map[string]string `yaml:"labelSelectors"`
				ExpressionSelectors []struct {
					Key      string   `yaml:"key"`
					Operator string   `yaml:"operator"`
					Values   []string `yaml:"values"`
				} `yaml:"expressionSelectors"`
			} `yaml:"selector"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(raw, &chaos); err != nil {
		t.Fatal(err)
	}
	if chaos.Kind != "PodChaos" {
		t.Fatalf("kind = %q, want PodChaos", chaos.Kind)
	}
	sel := chaos.Spec.Selector
	if len(sel.Namespaces) != 0 {
		t.Errorf("the selector lists namespaces %v; a tenant namespace is composed by pkg/naming, so select tenant pods by label", sel.Namespaces)
	}
	tenantLabel := false
	for _, e := range sel.ExpressionSelectors {
		if e.Key == "runtime.getloopscale.com/tenant" && e.Operator == "Exists" {
			tenantLabel = true
		}
	}
	if !tenantLabel {
		t.Errorf("the selector does not require the runtime.getloopscale.com/tenant pod label (expressionSelectors, operator Exists): %+v", sel.ExpressionSelectors)
	}
	if got := sel.LabelSelectors["app.kubernetes.io/managed-by"]; got != "loop-runtime" {
		t.Errorf("labelSelectors app.kubernetes.io/managed-by = %q, want loop-runtime", got)
	}
}
