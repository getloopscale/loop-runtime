// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
)

// Kubectl runs kubectl with args and returns its standard output.
type Kubectl func(ctx context.Context, args ...string) (string, error)

// ClusterSampler reads every cluster of Contexts. The numbers come from the metrics store
// where it has series of the cluster, and from the cluster's API otherwise; the instance
// types, which the store does not carry, always come from the nodes.
type ClusterSampler struct {
	Contexts []string
	Kubectl  Kubectl
	// Metrics is nil when the run has no metrics store.
	Metrics *MetricsStore
	Clock   func() time.Time
}

// Sample reads the clusters side by side. A cluster that does not answer is in the sample
// with its error; a sample in which none answers is an error.
func (s ClusterSampler) Sample(ctx context.Context) (Sample, error) {
	clock := s.Clock
	if clock == nil {
		clock = time.Now
	}
	sample := Sample{At: clock(), Clusters: make([]ClusterSample, len(s.Contexts))}
	var store map[string]ClusterSample
	var storeErr error
	var wg sync.WaitGroup
	if s.Metrics != nil {
		wg.Add(1)
		go func() { defer wg.Done(); store, storeErr = s.Metrics.Clusters(ctx) }()
	}
	for i, name := range s.Contexts {
		wg.Add(1)
		go func() { defer wg.Done(); sample.Clusters[i] = kubectlCluster(ctx, s.Kubectl, name) }()
	}
	wg.Wait()
	answered := 0
	for i, c := range sample.Clusters {
		if from, ok := store[c.Name]; ok && from.Nodes > 0 {
			from.InstanceTypes, from.MaxPodsPerNode = c.InstanceTypes, c.MaxPodsPerNode
			from.Source, from.Error = "metrics-store", c.Error
			sample.Clusters[i] = from
		} else if storeErr != nil && c.Error == "" {
			sample.Clusters[i].Error = "the metrics store: " + storeErr.Error()
		}
		if c.Error == "" {
			answered++
		}
	}
	if answered == 0 {
		return sample, fmt.Errorf("no cluster answered: %s", sample.Clusters[0].Error)
	}
	return sample, nil
}

type nodeList struct {
	Items []struct {
		Metadata struct {
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
		Status struct {
			Allocatable map[string]string `json:"allocatable"`
		} `json:"status"`
	} `json:"items"`
}

type podList struct {
	Items []struct {
		Spec struct {
			Containers []struct {
				Resources struct {
					Requests map[string]string `json:"requests"`
				} `json:"resources"`
			} `json:"containers"`
		} `json:"spec"`
		Status struct {
			Phase      string `json:"phase"`
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
				Reason string `json:"reason"`
			} `json:"conditions"`
		} `json:"status"`
	} `json:"items"`
}

// kubectlCluster reads one cluster from its API: nodes, their types and allocatable, and
// the requests of the pods that hold their place (Pending and Running).
func kubectlCluster(ctx context.Context, kubectl Kubectl, name string) ClusterSample {
	c := ClusterSample{Name: name, Source: "kubectl", InstanceTypes: map[string]int{}}
	raw, err := kubectl(ctx, "--context", name, "--request-timeout=60s", "get", "nodes", "-o", "json")
	if err != nil {
		c.Error = err.Error()
		return c
	}
	var nodes nodeList
	if err := json.Unmarshal([]byte(raw), &nodes); err != nil {
		c.Error = "the nodes are not JSON: " + err.Error()
		return c
	}
	var cpuMilli, memory int64
	for _, n := range nodes.Items {
		c.Nodes++
		c.InstanceTypes[n.Metadata.Labels["node.kubernetes.io/instance-type"]]++
		cpuMilli += quantity(n.Status.Allocatable["cpu"]).MilliValue()
		memory += quantity(n.Status.Allocatable["memory"]).Value()
		pods := int(quantity(n.Status.Allocatable["pods"]).Value())
		c.PodsAllocatable += pods
		c.MaxPodsPerNode = max(c.MaxPodsPerNode, pods)
	}
	c.CPUAllocatable, c.MemoryAllocatable = float64(cpuMilli)/1000, float64(memory)

	raw, err = kubectl(ctx, "--context", name, "--request-timeout=60s", "get", "pods", "--all-namespaces", "-o", "json")
	if err != nil {
		c.Error = err.Error()
		return c
	}
	var pods podList
	if err := json.Unmarshal([]byte(raw), &pods); err != nil {
		c.Error = "the pods are not JSON: " + err.Error()
		return c
	}
	cpuMilli, memory = 0, 0
	for _, p := range pods.Items {
		if p.Status.Phase != "Running" && p.Status.Phase != "Pending" {
			continue
		}
		if p.Status.Phase == "Running" {
			c.PodsRunning++
		}
		for _, cond := range p.Status.Conditions {
			if cond.Type == "PodScheduled" && cond.Status == "False" && cond.Reason == "Unschedulable" {
				c.PodsPending++
			}
		}
		for _, container := range p.Spec.Containers {
			cpuMilli += quantity(container.Resources.Requests["cpu"]).MilliValue()
			memory += quantity(container.Resources.Requests["memory"]).Value()
		}
	}
	c.CPURequested, c.MemoryRequested = float64(cpuMilli)/1000, float64(memory)
	return c
}

// quantity parses a Kubernetes quantity; an empty or malformed one is zero.
func quantity(s string) *resource.Quantity {
	q, err := resource.ParseQuantity(s)
	if err != nil {
		return resource.NewQuantity(0, resource.DecimalSI)
	}
	return &q
}

// MetricsStore reads the platform's metrics store (Prometheus), whose series name their
// cluster in ClusterLabel.
type MetricsStore struct {
	URL          string
	Client       *http.Client
	ClusterLabel string
}

// Clusters reads, per cluster, the nodes, the allocatable CPU, memory and pod slots, the
// requests of the pods that hold their place and the pods that cannot be scheduled, from
// kube-state-metrics.
func (m *MetricsStore) Clusters(ctx context.Context) (map[string]ClusterSample, error) {
	by := m.ClusterLabel
	active := fmt.Sprintf(`max by (%[1]s, namespace, pod) (kube_pod_status_phase{phase=~"Pending|Running"} == 1)`, by)
	queries := []struct {
		query string
		set   func(*ClusterSample, float64)
	}{
		{fmt.Sprintf(`count by (%s) (kube_node_info)`, by), func(c *ClusterSample, v float64) { c.Nodes = int(v) }},
		{fmt.Sprintf(`sum by (%[1]s) (kube_node_status_allocatable{resource="cpu"})`, by), func(c *ClusterSample, v float64) { c.CPUAllocatable = v }},
		{fmt.Sprintf(`sum by (%[1]s) (kube_node_status_allocatable{resource="memory"})`, by), func(c *ClusterSample, v float64) { c.MemoryAllocatable = v }},
		{fmt.Sprintf(`sum by (%[1]s) (kube_node_status_allocatable{resource="pods"})`, by), func(c *ClusterSample, v float64) { c.PodsAllocatable = int(v) }},
		{fmt.Sprintf(`sum by (%[1]s) (kube_pod_container_resource_requests{resource="cpu"} * on (%[1]s, namespace, pod) group_left () %[2]s)`, by, active), func(c *ClusterSample, v float64) { c.CPURequested = v }},
		{fmt.Sprintf(`sum by (%[1]s) (kube_pod_container_resource_requests{resource="memory"} * on (%[1]s, namespace, pod) group_left () %[2]s)`, by, active), func(c *ClusterSample, v float64) { c.MemoryRequested = v }},
		{fmt.Sprintf(`sum by (%[1]s) (kube_pod_status_phase{phase="Running"})`, by), func(c *ClusterSample, v float64) { c.PodsRunning = int(v) }},
		{fmt.Sprintf(`sum by (%[1]s) (kube_pod_status_unschedulable)`, by), func(c *ClusterSample, v float64) { c.PodsPending = int(v) }},
		{reachableCPUQuery(by), func(c *ClusterSample, v float64) { c.CPUReachableFree = &v }},
	}
	out := map[string]ClusterSample{}
	for _, q := range queries {
		values, err := m.query(ctx, q.query)
		if err != nil {
			return nil, err
		}
		for cluster, v := range values {
			c := out[cluster]
			c.Name = cluster
			q.set(&c, v)
			out[cluster] = c
		}
	}
	return out, nil
}

// reachableCPUQuery is the CPU each cell can reach, from the series load-aware placement reads
// (the loop-runtime-cells group of infra/helm/monitoring/tenant-app-recording-rules.yml): app
// nodes' allocatable, plus the NodePools' unprovisioned limits, less the requests of the
// scheduled and pending pods. A cell with no pool or no pending pod has no series for them.
func reachableCPUQuery(by string) string {
	nodes := fmt.Sprintf(`sum by (%s) (loop_runtime_cell_resource:kube_node_status_allocatable:sum{resource="cpu"})`, by)
	orZero := func(series string) string {
		return fmt.Sprintf(`(sum by (%[1]s) (%[2]s{resource="cpu"}) or on (%[1]s) %[3]s * 0)`, by, series, nodes)
	}
	return fmt.Sprintf(`%[2]s + on (%[1]s) %[3]s - on (%[1]s) %[4]s`, by, nodes,
		orZero("loop_runtime_cell_resource:kube_nodepool_headroom:sum"),
		orZero("loop_runtime_cell_state_resource:kube_pod_container_resource_requests:sum"))
}

// query runs an instant query and returns its value by cluster.
func (m *MetricsStore) query(ctx context.Context, query string) (map[string]float64, error) {
	samples, err := m.vector(ctx, query)
	if err != nil {
		return nil, err
	}
	values := map[string]float64{}
	for _, sm := range samples {
		values[sm.Metric[m.ClusterLabel]] = sm.Value
	}
	return values, nil
}

// storeSample is one element of an instant vector.
type storeSample struct {
	Metric map[string]string
	Value  float64
}

// vector runs an instant query at the store's time and returns its samples with their labels.
func (m *MetricsStore) vector(ctx context.Context, query string) ([]storeSample, error) {
	return m.vectorAt(ctx, query, time.Time{})
}

// vectorAt runs an instant query evaluated at a given time, or at the store's time when it is
// zero.
func (m *MetricsStore) vectorAt(ctx context.Context, query string, at time.Time) ([]storeSample, error) {
	target := strings.TrimRight(m.URL, "/") + "/api/v1/query?query=" + url.QueryEscape(query)
	if !at.IsZero() {
		target += "&time=" + strconv.FormatInt(at.Unix(), 10)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	resp, err := m.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("query %s: %w", query, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("query %s: HTTP %d: %.300s", query, resp.StatusCode, raw)
	}
	var answer struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  []any             `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil || answer.Status != "success" {
		return nil, errors.Join(fmt.Errorf("query %s: the answer is not a successful vector", query), err)
	}
	var out []storeSample
	for _, r := range answer.Data.Result {
		if len(r.Value) != 2 {
			continue
		}
		s, _ := r.Value[1].(string)
		v, err := strconv.ParseFloat(s, 64)
		// A NaN or an infinity is no measure: the series counts as unmeasured.
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		out = append(out, storeSample{Metric: r.Metric, Value: v})
	}
	return out, nil
}

// rangeMax runs a range query from start to end, one evaluation every step from start, and
// returns each series with its highest value. Unlike a subquery, its evaluations line up with
// start, not with the epoch.
func (m *MetricsStore) rangeMax(ctx context.Context, query string, start, end time.Time, step time.Duration) ([]storeSample, error) {
	v := url.Values{}
	v.Set("query", query)
	v.Set("start", strconv.FormatInt(start.Unix(), 10))
	v.Set("end", strconv.FormatInt(end.Unix(), 10))
	v.Set("step", strconv.Itoa(int(step.Seconds())))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(m.URL, "/")+"/api/v1/query_range?"+v.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := m.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("query %s: %w", query, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("query %s: HTTP %d: %.300s", query, resp.StatusCode, raw)
	}
	var answer struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Values [][]any           `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil || answer.Status != "success" {
		return nil, errors.Join(fmt.Errorf("query %s: the answer is not a successful matrix", query), err)
	}
	var out []storeSample
	for _, r := range answer.Data.Result {
		highest, found := math.Inf(-1), false
		for _, point := range r.Values {
			if len(point) != 2 {
				continue
			}
			s, _ := point[1].(string)
			if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
				highest, found = math.Max(highest, f), true
			}
		}
		if found {
			out = append(out, storeSample{Metric: r.Metric, Value: highest})
		}
	}
	return out, nil
}
