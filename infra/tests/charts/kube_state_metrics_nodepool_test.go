// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The metrics store records each cell's NodePool headroom from series a cell's
// kube-state-metrics exports from the NodePool objects (#988). A rule that reads a family the
// exporter does not produce, or an exporter not allowed to list NodePools, leaves the headroom
// empty: every cell looks as if its pool were full and placement favours the cell that
// already grew. The release is rendered as the cell helmfile installs it.
func TestCellKubeStateMetricsExportsTheNodePoolSeriesTheStoreRecords(t *testing.T) {
	raw, _ := storeRecordingRules(t)
	// An input family, not a recorded name such as loop_runtime_cell_resource:kube_nodepool_headroom:sum.
	var read []string
	for _, m := range regexp.MustCompile(`(?:^|[^:\w])(kube_nodepool_\w+)`).FindAllStringSubmatch(string(raw), -1) {
		read = append(read, m[1])
	}
	read = slices.Compact(slices.Sorted(slices.Values(read)))
	if len(read) == 0 {
		t.Fatal("the recording rules read no kube_nodepool_ family: the headroom rule is gone")
	}

	for env, outputs := range map[string][]string{"staging": stagingOutputs, "preprod": preprodOutputs} {
		t.Run(env, func(t *testing.T) {
			extraEnv := append(slices.Concat(helmfileBuildEnv, outputs), "LOOP_RUNTIME_CELL_CONTEXT=cell-0")
			rendered := renderThirdPartyRelease(t, "cell.helmfile.yaml.gotmpl", env, "kube-state-metrics", extraEnv...)

			exported := nodePoolFamilies(t, rendered)
			for _, family := range read {
				if !slices.Contains(exported, family) {
					t.Errorf("the recording rules read %s; kube-state-metrics exports only %v", family, exported)
				}
			}
			if !grantsListWatchOnNodePools(t, rendered) {
				t.Error("kube-state-metrics' ClusterRole does not list and watch karpenter.sh nodepools")
			}
			if !strings.Contains(rendered, "--custom-resource-state-config-file=") {
				t.Error("kube-state-metrics does not load its custom resource state config")
			}
		})
	}
}

// nodePoolFamilies are the metric families the rendered custom resource state config
// produces from karpenter.sh NodePools.
func nodePoolFamilies(t *testing.T, rendered string) []string {
	t.Helper()
	var families []string
	for _, cm := range renderedObjectsOfKind(t, rendered, "ConfigMap") {
		text, _ := dig(cm, "data", "config.yaml").(string)
		if text == "" {
			continue
		}
		var config struct {
			Spec struct {
				Resources []struct {
					GroupVersionKind struct{ Group, Kind string } `yaml:"groupVersionKind"`
					MetricNamePrefix string                       `yaml:"metricNamePrefix"`
					Metrics          []struct{ Name string }      `yaml:"metrics"`
				} `yaml:"resources"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal([]byte(text), &config); err != nil {
			t.Fatalf("decode the custom resource state config: %v", err)
		}
		for _, r := range config.Spec.Resources {
			if r.GroupVersionKind.Group != "karpenter.sh" || r.GroupVersionKind.Kind != "NodePool" {
				continue
			}
			for _, m := range r.Metrics {
				families = append(families, r.MetricNamePrefix+"_"+m.Name)
			}
		}
	}
	return families
}

func grantsListWatchOnNodePools(t *testing.T, rendered string) bool {
	t.Helper()
	for _, role := range slices.Concat(renderedObjectsOfKind(t, rendered, "ClusterRole"), renderedObjectsOfKind(t, rendered, "Role")) {
		rules, _ := role["rules"].([]any)
		for _, rule := range rules {
			if ruleLists(rule, "apiGroups", "karpenter.sh") && ruleLists(rule, "resources", "nodepools") &&
				ruleLists(rule, "verbs", "list") && ruleLists(rule, "verbs", "watch") {
				return true
			}
		}
	}
	return false
}

func ruleLists(rule any, key, want string) bool {
	items, _ := dig(rule, key).([]any)
	return slices.Contains(items, any(want))
}
