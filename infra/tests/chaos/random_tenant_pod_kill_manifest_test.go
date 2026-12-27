// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package chaos_test

import (
	"os"
	"path/filepath"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// Chaos test C03 once listed two tenant namespaces by hand, in a shape no deploy creates
// (pkg/naming composes loop-runtime-<tenant>-<project>-<environment>), so it killed no
// tenant pod (#1429). The manifest must reach tenant app pods by the tenant label the
// manifest renderer sets, with no namespace list.
func TestRandomTenantPodKillSelectsTenantPodsByLabel(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("manifests", "random-tenant-pod-kill.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Spec struct {
			Selector struct {
				Namespaces          []string          `json:"namespaces"`
				LabelSelectors      map[string]string `json:"labelSelectors"`
				ExpressionSelectors []struct {
					Key      string   `json:"key"`
					Operator string   `json:"operator"`
					Values   []string `json:"values"`
				} `json:"expressionSelectors"`
			} `json:"selector"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	selector := manifest.Spec.Selector
	if len(selector.Namespaces) != 0 {
		t.Errorf("selector lists namespaces by hand %v; select tenant pods by the %s label instead", selector.Namespaces, naming.LabelTenant)
	}
	if _, ok := selector.LabelSelectors[naming.LabelTenant]; ok {
		t.Errorf("labelSelectors pins %s to one tenant; C03 targets every tenant's pods", naming.LabelTenant)
	}
	found := false
	for _, expr := range selector.ExpressionSelectors {
		if expr.Key == naming.LabelTenant && expr.Operator == "Exists" {
			found = true
		}
	}
	if !found {
		t.Errorf("selector has no expression %s Exists: %+v", naming.LabelTenant, selector.ExpressionSelectors)
	}
	if selector.LabelSelectors["app.kubernetes.io/managed-by"] != "loop-runtime" {
		t.Errorf("selector no longer limits the kill to pods managed by loop-runtime: %v", selector.LabelSelectors)
	}
}
