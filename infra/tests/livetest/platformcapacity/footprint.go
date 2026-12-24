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

// cAdvisor is scraped once a minute: the cell agent keeps the chart's default interval and its
// job sets none (infra/helm/monitoring/values-prometheus-scrape-jobs.yaml). A rate needs two
// scrapes, and Prometheus advises a window of four. So the CPU mean needs a load of two minutes,
// and the CPU peak is the highest four minute rate whose window lies inside the load.
const (
	CadvisorScrapeInterval = time.Minute
	MinFootprintWindow     = 2 * CadvisorScrapeInterval
	CPUPeakRateWindow      = 4 * CadvisorScrapeInterval
)

// LoadWindow is the span of a step's load: every footprint query is evaluated at End.
type LoadWindow struct {
	End      time.Time     `json:"end"`
	Duration time.Duration `json:"duration"`
}

// ContainerUsage is one container of one of the run's app pods, over a step's load. A value
// the store had no series for is nil.
type ContainerUsage struct {
	Cluster   string `json:"cluster"`
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
	Container string `json:"container"`
	TenantID  string `json:"tenant_id"`
	Project   string `json:"project,omitempty"`
	// The requests the container declares.
	CPURequestCores    *float64 `json:"cpu_request_cores,omitempty"`
	MemoryRequestBytes *float64 `json:"memory_request_bytes,omitempty"`
	// CPUAvgCores is the mean over the load; CPUPeakCores the highest CPUPeakRateWindow rate
	// inside it; MemoryMaxBytes the highest working set in it.
	CPUAvgCores    *float64 `json:"cpu_avg_cores,omitempty"`
	CPUPeakCores   *float64 `json:"cpu_peak_cores,omitempty"`
	MemoryMaxBytes *float64 `json:"memory_max_bytes,omitempty"`
}

// AppPod is one active pod of a tenant app at the end of the load.
type AppPod struct {
	Cluster   string `json:"cluster"`
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
	TenantID  string `json:"tenant_id"`
	Project   string `json:"project,omitempty"`
}

// AppPods is every active pod of a tenant app at the end of the load, and their containers.
type AppPods struct {
	Pods       []AppPod
	Containers []ContainerUsage
}

// FootprintSampler reads the app pods on the cells over a step's load. A Sampler may be one;
// each step then keeps its footprint.
type FootprintSampler interface {
	AppContainers(ctx context.Context, w LoadWindow) (AppPods, error)
}

// RunningApp is an app of the run that served when its step's load began.
type RunningApp struct {
	TenantID string `json:"tenant_id"`
	Project  string `json:"project"`
}

// FootprintExpectation is what a step's footprint must cover to be a proof: every running app
// and every cell, over a load long enough to measure.
type FootprintExpectation struct {
	Apps   []RunningApp
	Cells  int
	Window LoadWindow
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
// Each distribution counts the containers that measure had a value for.
type ContainerFootprint struct {
	Containers     int          `json:"containers"`
	CPUAvgCores    Distribution `json:"cpu_avg_cores"`
	CPUPeakCores   Distribution `json:"cpu_peak_cores"`
	MemoryMaxBytes Distribution `json:"memory_max_bytes"`
}

// CellFootprint is the requests the run's app pods hold on one cell, sidecar included.
type CellFootprint struct {
	Cell string `json:"cell"`
	Pods int    `json:"pods"`
	// Requested counts every request measured plus the projected sidecar of each pod that has
	// none; Projected* is that projection alone.
	CPURequestedCores        float64 `json:"cpu_requested_cores"`
	MemoryRequestedBytes     float64 `json:"memory_requested_bytes"`
	ProjectedCPUCores        float64 `json:"projected_sidecar_cpu_cores,omitempty"`
	ProjectedMemoryBytes     float64 `json:"projected_sidecar_memory_bytes,omitempty"`
	PodsWithSidecar          int     `json:"pods_with_sidecar"`
	PodsWithProjectedSidecar int     `json:"pods_with_projected_sidecar,omitempty"`
}

// StepFootprint is the CPU and memory of the run's app pods over a step's load.
type StepFootprint struct {
	Window LoadWindow `json:"window"`
	// CPUPeakWindow is the rate window of the CPU peak.
	CPUPeakWindow time.Duration      `json:"cpu_peak_window"`
	Pods          int                `json:"pods"`
	App           ContainerFootprint `json:"app"`
	Sidecar       ContainerFootprint `json:"sidecar"`
	Cells         []CellFootprint    `json:"cells"`
	// Proof is true only when the footprint covers every running app and every cell, every pod
	// carried its app container and the sidecar, and every request and usage was measured.
	// NotProof says why it is not.
	Proof    bool     `json:"proof"`
	NotProof []string `json:"not_proof,omitempty"`
	Error    string   `json:"error,omitempty"`
}

// Footprint reduces the app pods of the run's tenants on the cells to a step's footprint.
// Pods of other tenants, or outside a cell, do not count.
func Footprint(found AppPods, want FootprintExpectation) StepFootprint {
	ours := map[string]bool{}
	for _, a := range want.Apps {
		ours[a.TenantID] = true
	}
	type podKey struct{ cluster, namespace, pod string }
	pods := map[podKey]AppPod{}
	for _, p := range found.Pods {
		if ours[p.TenantID] && isCell(p.Cluster) {
			pods[podKey{p.Cluster, p.Namespace, p.Pod}] = p
		}
	}
	containers := map[podKey][]ContainerUsage{}
	for _, c := range found.Containers {
		k := podKey{c.Cluster, c.Namespace, c.Pod}
		if _, listed := pods[k]; listed {
			containers[k] = append(containers[k], c)
		}
	}
	keys := make([]podKey, 0, len(pods))
	for k := range pods {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		return a.cluster+"/"+a.namespace+"/"+a.pod < b.cluster+"/"+b.namespace+"/"+b.pod
	})

	f := StepFootprint{Window: want.Window, CPUPeakWindow: CPUPeakRateWindow, Pods: len(keys)}
	var app, sidecar usageSet
	byCell := map[string]*CellFootprint{}
	projected, noApp, noCPURequest, noMemoryRequest := 0, 0, 0, 0
	measuredProjects := map[string]map[string]bool{}
	for _, k := range keys {
		cell := byCell[k.cluster]
		if cell == nil {
			cell = &CellFootprint{Cell: k.cluster}
			byCell[k.cluster] = cell
		}
		cell.Pods++
		hasSidecar, hasApp := false, false
		for _, c := range containers[k] {
			if c.CPURequestCores == nil {
				noCPURequest++
			} else {
				cell.CPURequestedCores += *c.CPURequestCores
			}
			if c.MemoryRequestBytes == nil {
				noMemoryRequest++
			} else {
				cell.MemoryRequestedBytes += *c.MemoryRequestBytes
			}
			if c.Container == SidecarContainer {
				hasSidecar = true
				sidecar.add(c)
			} else {
				hasApp = true
				app.add(c)
			}
		}
		if hasApp {
			p := pods[k]
			if measuredProjects[p.TenantID] == nil {
				measuredProjects[p.TenantID] = map[string]bool{}
			}
			measuredProjects[p.TenantID][p.Project] = true
		} else {
			noApp++
		}
		if hasSidecar {
			cell.PodsWithSidecar++
			continue
		}
		projected++
		cell.PodsWithProjectedSidecar++
		cell.ProjectedCPUCores += SidecarCPURequestCores
		cell.ProjectedMemoryBytes += SidecarMemoryRequestBytes
		cell.CPURequestedCores += SidecarCPURequestCores
		cell.MemoryRequestedBytes += SidecarMemoryRequestBytes
	}
	f.App, f.Sidecar = app.footprint(), sidecar.footprint()
	for _, name := range sortedKeys(byCell) {
		c := byCell[name]
		c.CPURequestedCores, c.ProjectedCPUCores = roundTo(c.CPURequestedCores, 3), roundTo(c.ProjectedCPUCores, 3)
		f.Cells = append(f.Cells, *c)
	}

	why := func(format string, args ...any) { f.NotProof = append(f.NotProof, fmt.Sprintf(format, args...)) }
	if f.Pods == 0 {
		why("no app pod of the run was measured on a cell")
	}
	if want.Window.Duration < MinFootprintWindow {
		why("the load of %s is shorter than the %s a CPU mean needs at a scrape every %s", want.Window.Duration, MinFootprintWindow, CadvisorScrapeInterval)
	} else if want.Window.Duration < CPUPeakRateWindow+CadvisorScrapeInterval {
		why("the load of %s is too short for a CPU peak: its %s rate window and one scrape after it need %s", want.Window.Duration, CPUPeakRateWindow, CPUPeakRateWindow+CadvisorScrapeInterval)
	}
	// An app counts as measured once its tenant has as many projects with an app container as
	// it has running apps: the pods' project label need not be the project's name.
	runningPerTenant := map[string]int{}
	for _, a := range want.Apps {
		runningPerTenant[a.TenantID]++
	}
	unmeasuredApps := 0
	for tenant, n := range runningPerTenant {
		unmeasuredApps += max(n-len(measuredProjects[tenant]), 0)
	}
	if unmeasuredApps > 0 {
		why("%d of %d running apps have no pod measured with its app container", unmeasuredApps, len(want.Apps))
	}
	if want.Cells > 0 && len(byCell) < want.Cells {
		why("%d of %d cells hold none of the run's pods", want.Cells-len(byCell), want.Cells)
	}
	if noApp > 0 {
		why("%d of %d pods have no app container", noApp, f.Pods)
	}
	if projected > 0 && f.Pods > 0 {
		why("%d of %d pods have no %s container: its request is projected and its usage unmeasured", projected, f.Pods, SidecarContainer)
	}
	if noCPURequest > 0 {
		why("%d containers have no CPU request series", noCPURequest)
	}
	if noMemoryRequest > 0 {
		why("%d containers have no memory request series", noMemoryRequest)
	}
	for _, role := range []struct {
		name string
		c    ContainerFootprint
	}{{"app", f.App}, {SidecarContainer, f.Sidecar}} {
		for _, m := range []struct {
			name string
			d    Distribution
		}{{"CPU mean", role.c.CPUAvgCores}, {"CPU peak", role.c.CPUPeakCores}, {"memory max", role.c.MemoryMaxBytes}} {
			if missing := role.c.Containers - m.d.Count; missing > 0 {
				why("%d of %d %s containers have no %s", missing, role.c.Containers, role.name, m.name)
			}
		}
	}
	f.Proof = len(f.NotProof) == 0
	return f
}

type usageSet struct {
	n                    int
	cpuAvg, cpuPeak, mem []float64
}

// add keeps each measure the container has, on its own.
func (s *usageSet) add(c ContainerUsage) {
	s.n++
	if c.CPUAvgCores != nil {
		s.cpuAvg = append(s.cpuAvg, *c.CPUAvgCores)
	}
	if c.CPUPeakCores != nil {
		s.cpuPeak = append(s.cpuPeak, *c.CPUPeakCores)
	}
	if c.MemoryMaxBytes != nil {
		s.mem = append(s.mem, *c.MemoryMaxBytes)
	}
}

func (s usageSet) footprint() ContainerFootprint {
	return ContainerFootprint{Containers: s.n, CPUAvgCores: distribute(s.cpuAvg), CPUPeakCores: distribute(s.cpuPeak), MemoryMaxBytes: distribute(s.mem)}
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

// AppContainers implements FootprintSampler from the metrics store, every query evaluated at
// the end of the load: the pods from the recording rule, each container's requests from
// kube-state-metrics, and its usage from cAdvisor (the kubernetes-nodes-cadvisor scrape job).
// A container is one series however many exporters or cAdvisor ids report it: requests and the
// working set take the highest, and CPU adds the rate of each id once.
func (s ClusterSampler) AppContainers(ctx context.Context, w LoadWindow) (AppPods, error) {
	if s.Metrics == nil {
		return AppPods{}, errors.New("no metrics store: the containers' usage comes from cAdvisor there")
	}
	by := s.Metrics.ClusterLabel
	seconds := func(d time.Duration) string { return fmt.Sprintf("%ds", int(d.Seconds())) }
	span, step := seconds(w.Duration), seconds(CadvisorScrapeInterval)
	// The peak's rates end inside the load and look back CPUPeakRateWindow: their ends span
	// what the load leaves after the first window.
	peakSpan := seconds(max(w.Duration-CPUPeakRateWindow, CadvisorScrapeInterval))
	pods := appPodSeries(by)
	keep := fmt.Sprintf(`* on (%[1]s, namespace, pod) group_left (tenant_id, project) %[2]s`, by, pods)
	group := fmt.Sprintf(`%s, namespace, pod, container`, by)
	cpu := func(window string) string {
		return fmt.Sprintf(`sum by (%[1]s) (max by (%[1]s, id) (rate(container_cpu_usage_seconds_total{container!="",container!="POD"}[%[2]s])))`, group, window)
	}
	at := func(query string) ([]storeSample, error) { return s.Metrics.vectorAt(ctx, query, w.End) }

	var out AppPods
	samples, err := at(fmt.Sprintf(`max by (%s, namespace, pod, tenant_id, project) (%s)`, by, pods))
	if err != nil {
		return AppPods{}, err
	}
	for _, sm := range samples {
		if sm.Metric["pod"] == "" {
			continue
		}
		out.Pods = append(out.Pods, AppPod{Cluster: sm.Metric[by], Namespace: sm.Metric["namespace"], Pod: sm.Metric["pod"], TenantID: sm.Metric["tenant_id"], Project: sm.Metric["project"]})
	}

	queries := []struct {
		query string
		set   func(*ContainerUsage, float64)
	}{
		// Every container of the pods, with requests or without.
		{fmt.Sprintf(`max by (%[1]s, tenant_id, project) (max by (%[1]s) (kube_pod_container_info) %[2]s)`, group, keep), func(*ContainerUsage, float64) {}},
		{fmt.Sprintf(`max by (%[1]s, tenant_id, project) (max by (%[1]s) (kube_pod_container_resource_requests{resource="cpu"}) %[2]s)`, group, keep), func(c *ContainerUsage, v float64) { c.CPURequestCores = &v }},
		{fmt.Sprintf(`max by (%[1]s, tenant_id, project) (max by (%[1]s) (kube_pod_container_resource_requests{resource="memory"}) %[2]s)`, group, keep), func(c *ContainerUsage, v float64) { c.MemoryRequestBytes = &v }},
		{fmt.Sprintf(`max by (%[1]s, tenant_id, project) (%[2]s %[3]s)`, group, cpu(span), keep), func(c *ContainerUsage, v float64) { c.CPUAvgCores = &v }},
		{fmt.Sprintf(`max by (%[1]s, tenant_id, project) (max_over_time(%[2]s[%[3]s:%[4]s]) %[5]s)`, group, cpu(seconds(CPUPeakRateWindow)), peakSpan, step, keep), func(c *ContainerUsage, v float64) { c.CPUPeakCores = &v }},
		{fmt.Sprintf(`max by (%[1]s, tenant_id, project) (max_over_time(max by (%[1]s) (container_memory_working_set_bytes{container!="",container!="POD"})[%[2]s:%[3]s]) %[4]s)`, group, span, step, keep), func(c *ContainerUsage, v float64) { c.MemoryMaxBytes = &v }},
	}
	type key struct{ cluster, namespace, pod, container string }
	found := map[key]*ContainerUsage{}
	var order []key
	for i, q := range queries {
		samples, err := at(q.query)
		if err != nil {
			return AppPods{}, err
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
				c = &ContainerUsage{Cluster: k.cluster, Namespace: k.namespace, Pod: k.pod, Container: k.container, TenantID: sm.Metric["tenant_id"], Project: sm.Metric["project"]}
				found[k] = c
				order = append(order, k)
			}
			q.set(c, sm.Value)
		}
	}
	for _, k := range order {
		out.Containers = append(out.Containers, *found[k])
	}
	return out, nil
}
