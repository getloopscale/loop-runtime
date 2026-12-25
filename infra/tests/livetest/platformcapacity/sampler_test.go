// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const nodesJSON = `{"items":[
 {"metadata":{"labels":{"node.kubernetes.io/instance-type":"t3.large","eks.amazonaws.com/capacityType":"ON_DEMAND"}},
  "status":{"allocatable":{"cpu":"1930m","memory":"7364272Ki","pods":"35"}}},
 {"metadata":{"labels":{"node.kubernetes.io/instance-type":"t3.large"}},
  "status":{"allocatable":{"cpu":"1930m","memory":"7364272Ki","pods":"35"}}}]}`

const podsJSON = `{"items":[
 {"status":{"phase":"Running"},"spec":{"containers":[{"resources":{"requests":{"cpu":"100m","memory":"128Mi"}}},{"resources":{"requests":{"cpu":"0.25"}}}]}},
 {"status":{"phase":"Pending","conditions":[{"type":"PodScheduled","status":"False","reason":"Unschedulable"}]},"spec":{"containers":[{"resources":{"requests":{"cpu":"100m","memory":"128Mi"}}}]}},
 {"status":{"phase":"Pending"},"spec":{"containers":[{"resources":{}}]}},
 {"status":{"phase":"Succeeded"},"spec":{"containers":[{"resources":{"requests":{"cpu":"4"}}}]}}]}`

func fakeKubectl(t *testing.T, failing string) Kubectl {
	return func(_ context.Context, args ...string) (string, error) {
		line := strings.Join(args, " ")
		if failing != "" && strings.Contains(line, "--context "+failing+" ") {
			return "", fmt.Errorf("the API of %s does not answer", failing)
		}
		switch {
		case strings.Contains(line, "get nodes -o json"):
			return nodesJSON, nil
		case strings.Contains(line, "get pods --all-namespaces -o json"):
			return podsJSON, nil
		}
		t.Errorf("unexpected kubectl %s", line)
		return "", fmt.Errorf("unexpected")
	}
}

func TestKubectlCluster_CountsNodesTypesAllocatableAndRequests(t *testing.T) {
	c := kubectlCluster(context.Background(), fakeKubectl(t, ""), "cell-0")
	if c.Error != "" {
		t.Fatal(c.Error)
	}
	if c.Nodes != 2 || c.InstanceTypes["t3.large"] != 2 || c.MaxPodsPerNode != 35 || c.PodsAllocatable != 70 {
		t.Errorf("nodes %+v", c)
	}
	if c.CPUAllocatable != 3.86 || c.CPURequested != 0.45 {
		t.Errorf("cpu %v of %v", c.CPURequested, c.CPUAllocatable)
	}
	if c.MemoryRequested != 2*128*1024*1024 || c.MemoryAllocatable != 2*7364272*1024 {
		t.Errorf("memory %v of %v", c.MemoryRequested, c.MemoryAllocatable)
	}
	// A pod Pending because no node fits it is unschedulable; one waiting for its image is not.
	if c.PodsRunning != 1 || c.PodsPending != 1 || c.Source != "kubectl" {
		t.Errorf("pods %+v", c)
	}
}

func promStub(t *testing.T, values map[string]map[string]float64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query" {
			t.Errorf("path %s", r.URL.Path)
		}
		query := r.FormValue("query")
		var result []map[string]any
		for name, byCluster := range values {
			if !strings.Contains(query, name) {
				continue
			}
			for cluster, v := range byCluster {
				result = append(result, map[string]any{"metric": map[string]string{"cluster": cluster}, "value": []any{1.0, fmt.Sprint(v)}})
			}
			break
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": result}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestClusterSampler_TakesTheMetricsStoreWhereItHasTheClusterAndKubectlElsewhere(t *testing.T) {
	store := promStub(t, map[string]map[string]float64{
		"kube_node_info":                        {"cell-0": 3},
		`resource="cpu"} * on`:                  {"cell-0": 2.5},
		`resource="memory"} * on`:               {"cell-0": 4e9},
		`allocatable{resource="cpu"`:            {"cell-0": 5.79},
		`allocatable{resource="memory"`:         {"cell-0": 2.2e10},
		`allocatable{resource="pods"`:           {"cell-0": 105},
		`kube_pod_status_phase{phase="Running"`: {"cell-0": 60},
		"kube_pod_status_unschedulable":         {"cell-0": 2},
	})
	sampler := ClusterSampler{
		Contexts: []string{"cell-0", "secrets"}, Kubectl: fakeKubectl(t, ""),
		Metrics: &MetricsStore{URL: store.URL, Client: store.Client(), ClusterLabel: "cluster"},
		Clock:   func() time.Time { return time.Unix(0, 0) },
	}
	s, err := sampler.Sample(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	cell, secrets := s.Clusters[0], s.Clusters[1]
	if cell.Source != "metrics-store" || cell.Nodes != 3 || cell.CPURequested != 2.5 || cell.MemoryAllocatable != 2.2e10 ||
		cell.PodsAllocatable != 105 || cell.PodsRunning != 60 || cell.PodsPending != 2 {
		t.Errorf("cell-0 %+v", cell)
	}
	// The instance types come from the nodes themselves: the store does not carry them.
	if cell.InstanceTypes["t3.large"] != 2 || cell.MaxPodsPerNode != 35 {
		t.Errorf("cell-0 types %+v", cell)
	}
	// The store has no kube-state-metrics series of the secrets cluster.
	if secrets.Source != "kubectl" || secrets.Nodes != 2 {
		t.Errorf("secrets %+v", secrets)
	}
}

func TestClusterSampler_AClusterThatDoesNotAnswerIsNamedNotFatal(t *testing.T) {
	sampler := ClusterSampler{Contexts: []string{"cell-0", "build"}, Kubectl: fakeKubectl(t, "build")}
	s, err := sampler.Sample(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.Clusters[0].Error != "" || !strings.Contains(s.Clusters[1].Error, "does not answer") {
		t.Errorf("clusters %+v", s.Clusters)
	}
}

func TestClusterSampler_FailsWhenNoClusterAnswers(t *testing.T) {
	sampler := ClusterSampler{Contexts: []string{"build"}, Kubectl: fakeKubectl(t, "build")}
	if _, err := sampler.Sample(context.Background()); err == nil {
		t.Error("a sample of no cluster passed")
	}
}
