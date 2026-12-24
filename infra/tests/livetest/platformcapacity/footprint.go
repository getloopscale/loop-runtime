// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"time"
)

// The in-flight sidecar every app pod of a route carries (operators/internal/routes/sidecar.go,
// NewSidecar): its container name and the requests it declares. A pod measured without it gets
// these requests added as a projection, so a step's capacity counts the sidecar either way.
const (
	SidecarContainer          = "inflight-proxy"
	SidecarCPURequestCores    = 0.010
	SidecarMemoryRequestBytes = 32 << 20
)

// ContainerUsage is one container of one of the run's app pods, over a step's load. A usage
// the store had no series for is nil.
type ContainerUsage struct {
	Cluster   string `json:"cluster"`
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
	Container string `json:"container"`
	TenantID  string `json:"tenant_id"`
	// The requests the container declares.
	CPURequestCores    float64 `json:"cpu_request_cores"`
	MemoryRequestBytes float64 `json:"memory_request_bytes"`
	// CPUAvgCores is the mean over the load; CPUPeakCores the highest one-minute rate in it;
	// MemoryMaxBytes the highest working set in it.
	CPUAvgCores    *float64 `json:"cpu_avg_cores,omitempty"`
	CPUPeakCores   *float64 `json:"cpu_peak_cores,omitempty"`
	MemoryMaxBytes *float64 `json:"memory_max_bytes,omitempty"`
}

// FootprintSampler reads the containers of the app pods on the cells over the last window. A
// Sampler may be one; each step then keeps its footprint.
type FootprintSampler interface {
	AppContainers(ctx context.Context, window time.Duration) ([]ContainerUsage, error)
}

// Distribution is a set of numbers by nearest rank. Count is how many were measured.
type Distribution struct {
	Count int     `json:"count"`
	P50   float64 `json:"p50"`
	P95   float64 `json:"p95"`
	Max   float64 `json:"max"`
}

func distribute(values []float64) Distribution {
	if len(values) == 0 {
		return Distribution{}
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	rank := func(p float64) float64 { return sorted[max(int(math.Ceil(p*float64(len(sorted))))-1, 0)] }
	return Distribution{Count: len(sorted), P50: rank(0.50), P95: rank(0.95), Max: sorted[len(sorted)-1]}
}

// ContainerFootprint is what one role of container (the app, or the sidecar) used per pod.
type ContainerFootprint struct {
	Containers     int          `json:"containers"`
	CPUAvgCores    Distribution `json:"cpu_avg_cores"`
	CPUPeakCores   Distribution `json:"cpu_peak_cores"`
	MemoryMaxBytes Distribution `json:"memory_max_bytes"`
	// Unmeasured counts the containers the store had no usage for.
	Unmeasured int `json:"unmeasured,omitempty"`
}

// CellFootprint is the requests the run's app pods hold on one cell, sidecar included.
type CellFootprint struct {
	Cell string `json:"cell"`
	Pods int    `json:"pods"`
	// Requested counts every container measured plus the projected sidecar of each pod
	// that has none; Projected* is that projection alone.
	CPURequestedCores        float64 `json:"cpu_requested_cores"`
	MemoryRequestedBytes     float64 `json:"memory_requested_bytes"`
	ProjectedCPUCores        float64 `json:"projected_sidecar_cpu_cores,omitempty"`
	ProjectedMemoryBytes     float64 `json:"projected_sidecar_memory_bytes,omitempty"`
	PodsWithSidecar          int     `json:"pods_with_sidecar"`
	PodsWithProjectedSidecar int     `json:"pods_with_projected_sidecar,omitempty"`
}

// StepFootprint is the CPU and memory of the run's app pods over a step's load.
type StepFootprint struct {
	Pods    int                `json:"pods"`
	App     ContainerFootprint `json:"app"`
	Sidecar ContainerFootprint `json:"sidecar"`
	Cells   []CellFootprint    `json:"cells"`
	// Proof is true only when every pod carried the sidecar and every container was measured.
	// NotProof says why it is not.
	Proof    bool     `json:"proof"`
	NotProof []string `json:"not_proof,omitempty"`
	Error    string   `json:"error,omitempty"`
}

// Footprint reduces the containers of the run's tenants on the cells to a step's footprint.
// Containers of other tenants, or outside a cell, do not count.
func Footprint(containers []ContainerUsage, tenants []Tenant) StepFootprint {
	ours := map[string]bool{}
	for _, t := range tenants {
		if t.TenantID != "" {
			ours[t.TenantID] = true
		}
	}
	type podKey struct{ cluster, namespace, pod string }
	pods := map[podKey][]ContainerUsage{}
	for _, c := range containers {
		if !ours[c.TenantID] || !isCell(c.Cluster) {
			continue
		}
		k := podKey{c.Cluster, c.Namespace, c.Pod}
		pods[k] = append(pods[k], c)
	}
	keys := make([]podKey, 0, len(pods))
	for k := range pods {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		return a.cluster+"/"+a.namespace+"/"+a.pod < b.cluster+"/"+b.namespace+"/"+b.pod
	})

	f := StepFootprint{Pods: len(keys)}
	var app, sidecar usageSet
	byCell := map[string]*CellFootprint{}
	for _, k := range keys {
		cell := byCell[k.cluster]
		if cell == nil {
			cell = &CellFootprint{Cell: k.cluster}
			byCell[k.cluster] = cell
		}
		cell.Pods++
		hasSidecar := false
		for _, c := range pods[k] {
			cell.CPURequestedCores += c.CPURequestCores
			cell.MemoryRequestedBytes += c.MemoryRequestBytes
			if c.Container == SidecarContainer {
				hasSidecar = true
				sidecar.add(c)
			} else {
				app.add(c)
			}
		}
		if hasSidecar {
			cell.PodsWithSidecar++
			continue
		}
		cell.PodsWithProjectedSidecar++
		cell.ProjectedCPUCores += SidecarCPURequestCores
		cell.ProjectedMemoryBytes += SidecarMemoryRequestBytes
		cell.CPURequestedCores += SidecarCPURequestCores
		cell.MemoryRequestedBytes += SidecarMemoryRequestBytes
	}
	f.App, f.Sidecar = app.footprint(), sidecar.footprint()
	projected := 0
	for _, name := range sortedKeys(byCell) {
		c := byCell[name]
		c.CPURequestedCores, c.ProjectedCPUCores = roundTo(c.CPURequestedCores, 3), roundTo(c.ProjectedCPUCores, 3)
		f.Cells = append(f.Cells, *c)
		projected += c.PodsWithProjectedSidecar
	}
	switch {
	case f.Pods == 0:
		f.NotProof = append(f.NotProof, "no app pod of the run was measured on a cell")
	default:
		if projected > 0 {
			f.NotProof = append(f.NotProof, fmt.Sprintf("%d of %d pods have no %s container: its request is projected and its usage unmeasured", projected, f.Pods, SidecarContainer))
		}
		if n := f.App.Unmeasured + f.Sidecar.Unmeasured; n > 0 {
			f.NotProof = append(f.NotProof, fmt.Sprintf("%d containers have no usage in the metrics store", n))
		}
	}
	f.Proof = len(f.NotProof) == 0
	return f
}

type usageSet struct {
	n, unmeasured        int
	cpuAvg, cpuPeak, mem []float64
}

func (s *usageSet) add(c ContainerUsage) {
	s.n++
	if c.CPUAvgCores == nil || c.CPUPeakCores == nil || c.MemoryMaxBytes == nil {
		s.unmeasured++
		return
	}
	s.cpuAvg, s.cpuPeak, s.mem = append(s.cpuAvg, *c.CPUAvgCores), append(s.cpuPeak, *c.CPUPeakCores), append(s.mem, *c.MemoryMaxBytes)
}

func (s usageSet) footprint() ContainerFootprint {
	return ContainerFootprint{Containers: s.n, Unmeasured: s.unmeasured,
		CPUAvgCores: distribute(s.cpuAvg), CPUPeakCores: distribute(s.cpuPeak), MemoryMaxBytes: distribute(s.mem)}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func roundTo(v float64, digits int) float64 {
	p := math.Pow(10, float64(digits))
	return math.Round(v*p) / p
}

// appPodSeries is every active pod of a tenant app, with its tenant, from the recording rule
// loop_runtime_pod:kube_pod_labels:max (infra/helm/monitoring/tenant-app-recording-rules.yml).
func appPodSeries(by string) string {
	return fmt.Sprintf(`(loop_runtime_pod:kube_pod_labels:max * on (%[1]s, namespace, pod) group_left () max by (%[1]s, namespace, pod) (kube_pod_status_phase{phase=~"Pending|Running"} == 1))`, by)
}

// AppContainers implements FootprintSampler from the metrics store: requests from
// kube-state-metrics, usage from cAdvisor (the kubernetes-nodes-cadvisor scrape job), each
// container of a tenant app pod on its own.
func (s ClusterSampler) AppContainers(ctx context.Context, window time.Duration) ([]ContainerUsage, error) {
	if s.Metrics == nil {
		return nil, errors.New("no metrics store: the containers' usage comes from cAdvisor there")
	}
	by := s.Metrics.ClusterLabel
	span := fmt.Sprintf("%ds", int(max(window, 2*time.Minute).Seconds()))
	pods := appPodSeries(by)
	keep := fmt.Sprintf(`* on (%[1]s, namespace, pod) group_left (tenant_id) %[2]s`, by, pods)
	group := fmt.Sprintf(`%s, namespace, pod, container`, by)
	queries := []struct {
		query string
		set   func(*ContainerUsage, float64)
	}{
		// Every container of the pods, with requests or without.
		{fmt.Sprintf(`max by (%s, tenant_id) (kube_pod_container_info %s)`, group, keep), func(*ContainerUsage, float64) {}},
		{fmt.Sprintf(`sum by (%s, tenant_id) (kube_pod_container_resource_requests{resource="cpu"} %s)`, group, keep), func(c *ContainerUsage, v float64) { c.CPURequestCores = v }},
		{fmt.Sprintf(`sum by (%s, tenant_id) (kube_pod_container_resource_requests{resource="memory"} %s)`, group, keep), func(c *ContainerUsage, v float64) { c.MemoryRequestBytes = v }},
		{fmt.Sprintf(`sum by (%[1]s, tenant_id) (sum by (%[1]s) (rate(container_cpu_usage_seconds_total{container!="",container!="POD"}[%[2]s])) %[3]s)`, group, span, keep), func(c *ContainerUsage, v float64) { c.CPUAvgCores = &v }},
		{fmt.Sprintf(`sum by (%[1]s, tenant_id) (max_over_time(sum by (%[1]s) (rate(container_cpu_usage_seconds_total{container!="",container!="POD"}[1m]))[%[2]s:30s]) %[3]s)`, group, span, keep), func(c *ContainerUsage, v float64) { c.CPUPeakCores = &v }},
		{fmt.Sprintf(`sum by (%[1]s, tenant_id) (max_over_time(sum by (%[1]s) (container_memory_working_set_bytes{container!="",container!="POD"})[%[2]s:30s]) %[3]s)`, group, span, keep), func(c *ContainerUsage, v float64) { c.MemoryMaxBytes = &v }},
	}
	type key struct{ cluster, namespace, pod, container string }
	found := map[key]*ContainerUsage{}
	var order []key
	for i, q := range queries {
		samples, err := s.Metrics.vector(ctx, q.query)
		if err != nil {
			return nil, err
		}
		for _, sm := range samples {
			k := key{sm.Metric[by], sm.Metric["namespace"], sm.Metric["pod"], sm.Metric["container"]}
			if k.container == "" || k.pod == "" {
				continue
			}
			c := found[k]
			if c == nil {
				// Only kube_pod_container_info makes a container: a series of another query
				// without it is a pod that is gone.
				if i > 0 {
					continue
				}
				c = &ContainerUsage{Cluster: k.cluster, Namespace: k.namespace, Pod: k.pod, Container: k.container, TenantID: sm.Metric["tenant_id"]}
				found[k] = c
				order = append(order, k)
			}
			q.set(c, sm.Value)
		}
	}
	out := make([]ContainerUsage, 0, len(order))
	for _, k := range order {
		out = append(out, *found[k])
	}
	return out, nil
}
