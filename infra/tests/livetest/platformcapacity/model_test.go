// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// repoFile reads a file of this repository from the package's directory.
func repoFile(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "..", "..", path))
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func modelRow(t *testing.T, tier, limit string) Limit {
	t.Helper()
	for _, l := range CapacityModel(nil) {
		if l.Tier == tier && l.Limit == limit {
			return l
		}
	}
	t.Fatalf("the capacity model has no %s / %s row", tier, limit)
	return Limit{}
}

// The model is printed next to every run's numbers, and a run's verdict is read against it: it
// says what preprod configures, or the run seems to refute a stack nobody runs (#970).
func TestTheCapacityModelSaysHowManyAPIReplicasPreprodRuns(t *testing.T) {
	values := repoFile(t, "infra/helmfile/values/preprod/loop-runtime-api.yaml.gotmpl")
	number := func(key string) int {
		m := regexp.MustCompile(`(?m)^  ` + key + `: (\d+)$`).FindStringSubmatch(values)
		if m == nil {
			t.Fatalf("preprod's API values set no autoscaling.%s", key)
		}
		n, _ := strconv.Atoi(m[1])
		return n
	}
	want := fmt.Sprintf("%d to %d replicas, an HPA at %d%% CPU", number("minReplicas"), number("maxReplicas"), number("targetCPUUtilizationPercentage"))
	if api := modelRow(t, "control plane", "API"); !strings.HasPrefix(api.Value, want) {
		t.Errorf("the model's API row says %q, preprod runs %q", api.Value, want)
	}
}

func TestTheCapacityModelSaysWhetherPreprodsNodesGrow(t *testing.T) {
	autoscaler := regexp.MustCompile(`(?m)^  clusterAutoscaler: true\b`).MatchString(repoFile(t, "infra/helmfile/environments/preprod.yaml"))
	nodes := modelRow(t, "compute", "nodes")
	if says := strings.HasPrefix(nodes.Value, "Karpenter"); says != autoscaler {
		t.Errorf("preprod runs Karpenter: %v; the model's nodes row says %q", autoscaler, nodes.Value)
	}
	for _, l := range CapacityModel(nil) {
		text := l.Value + " " + l.Bound
		if autoscaler && (strings.Contains(text, "no Karpenter") || strings.Contains(text, "never grow")) {
			t.Errorf("the %s / %s row still describes fixed nodes: %q / %q", l.Tier, l.Limit, l.Value, l.Bound)
		}
	}
}

// Placement decides how the apps spread over the cells, so it decides whether the bound is
// one cell's pool or both cells' (#988): the model says the rule the metrics store records.
func TestTheCapacityModelSaysPlacementCountsThePoolLimit(t *testing.T) {
	counted := strings.Contains(repoFile(t, "infra/helm/monitoring/tenant-app-recording-rules.yml"),
		"record: loop_runtime_cell_resource:kube_nodepool_headroom:sum")
	placement := modelRow(t, "compute", "placement")
	if says := strings.Contains(placement.Value, "NodePool's unprovisioned limit"); says != counted {
		t.Errorf("the metrics store records the pool headroom: %v; the model's placement row says %q", counted, placement.Value)
	}
}
