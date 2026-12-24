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
	"strings"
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

// LoadWindow is the span of a step's load, from its first request to the return of its last:
// every footprint query is evaluated at End, over Duration.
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
	// Samples and CPUSamples are how many working-set and CPU samples cAdvisor took of the
	// container inside the load.
	Samples    *float64 `json:"samples,omitempty"`
	CPUSamples *float64 `json:"cpu_samples,omitempty"`
}

// AppPod is a pod of a tenant app that was active at some point of the load.
type AppPod struct {
	Cluster   string `json:"cluster"`
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
	TenantID  string `json:"tenant_id"`
	Project   string `json:"project,omitempty"`
}

// AppPods is every pod of a tenant app active during the load, and the containers they had at
// its end.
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
// and every cell of the run, by name, over a load long enough to measure.
type FootprintExpectation struct {
	Apps   []RunningApp
	Cells  []string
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
		if !ours[c.TenantID] || !isCell(c.Cluster) {
			continue
		}
		k := podKey{c.Cluster, c.Namespace, c.Pod}
		containers[k] = append(containers[k], c)
		// A pod that came up after the pod list's last evaluation still counts.
		if _, listed := pods[k]; !listed {
			pods[k] = AppPod{Cluster: c.Cluster, Namespace: c.Namespace, Pod: c.Pod, TenantID: c.TenantID, Project: c.Project}
		}
	}
	// A pod with no container at the end of the load ended during it: its containers were not
	// read, so it is not counted, and the step is no proof.
	ended := 0
	for k := range pods {
		if len(containers[k]) == 0 {
			ended++
			delete(pods, k)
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
	projected, noApp, noCPURequest, noMemoryRequest, fewSamples := 0, 0, 0, 0, 0
	measuredApps := map[RunningApp]bool{}
	// A scrape every CadvisorScrapeInterval leaves this many samples inside the load, give or
	// take the one at each edge.
	wantSamples := math.Floor(want.Window.Duration.Seconds()/CadvisorScrapeInterval.Seconds()) - 1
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
			if c.Samples == nil || *c.Samples < wantSamples || c.CPUSamples == nil || *c.CPUSamples < wantSamples {
				fewSamples++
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
			measuredApps[RunningApp{TenantID: p.TenantID, Project: p.Project}] = true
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
	unmeasuredApps := 0
	for _, a := range want.Apps {
		if !measuredApps[a] {
			unmeasuredApps++
		}
	}
	if unmeasuredApps > 0 {
		why("%d of %d running apps have no pod measured with its app container", unmeasuredApps, len(want.Apps))
	}
	expected := map[string]bool{}
	for _, c := range want.Cells {
		expected[c] = true
	}
	var empty, foreign []string
	for _, c := range want.Cells {
		if byCell[c] == nil {
			empty = append(empty, c)
		}
	}
	for _, c := range sortedKeys(byCell) {
		if !expected[c] {
			foreign = append(foreign, c)
		}
	}
	if len(want.Cells) == 0 {
		why("the run names no cell to cover")
	}
	if len(empty) > 0 {
		why("%d of %d cells hold none of the run's pods: %s", len(empty), len(want.Cells), strings.Join(empty, ", "))
	}
	if len(foreign) > 0 {
		why("pods of the run are on %s, which is not a cell of the run", strings.Join(foreign, ", "))
	}
	if ended > 0 {
		why("%d pods of the run ended during the load and were not measured", ended)
	}
	if noApp > 0 {
		why("%d of %d pods have no app container", noApp, f.Pods)
	}
	if projected > 0 && f.Pods > 0 {
		why("%d of %d pods have no %s container: its request is projected and its usage unmeasured", projected, f.Pods, SidecarContainer)
	}
	if fewSamples > 0 {
		why("%d containers have fewer than %.0f working-set or CPU samples inside the load", fewSamples, wantSamples)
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

// AppContainers implements FootprintSampler from the metrics store, over the load: the pods
// the recording rule lists at any point of it, each container's requests from
// kube-state-metrics at its end, and its usage from cAdvisor (the kubernetes-nodes-cadvisor
// scrape job) inside it. The sidecar is a native one, a restartable init container, which
// kube-state-metrics reports under its kube_pod_init_container_ series. A container is one
// series however many exporters or cAdvisor ids report it: requests and the working set take
// the highest, and CPU adds the rate of each id and processor once.
func (s ClusterSampler) AppContainers(ctx context.Context, w LoadWindow) (AppPods, error) {
	if s.Metrics == nil {
		return AppPods{}, errors.New("no metrics store: the containers' usage comes from cAdvisor there")
	}
	by := s.Metrics.ClusterLabel
	// The store's times are whole seconds: the window starts at the first second inside the
	// load and ends at the last, so no sample from before or after it counts.
	end := w.End.Truncate(time.Second)
	start := w.End.Add(-w.Duration)
	if t := start.Truncate(time.Second); t.Before(start) {
		start = t.Add(time.Second)
	}
	spanned := max(end.Sub(start), time.Second)
	span := promSeconds(spanned)
	// A range query evaluates from its start every step: started a whole number of steps
	// before the end, its last evaluation is the end itself.
	alignedTo := func(from time.Duration) time.Time {
		return end.Add(-time.Duration(int64(max(from, 0)/CadvisorScrapeInterval)) * CadvisorScrapeInterval)
	}
	pods := appPodSeries(by)
	keep := fmt.Sprintf(`* on (%[1]s, namespace, pod) group_left (tenant_id, project) %[2]s`, by, pods)
	group := fmt.Sprintf(`%s, namespace, pod, container`, by)
	cpu := func(window string) string {
		return fmt.Sprintf(`sum by (%[1]s) (max by (%[1]s, id, cpu) (rate(container_cpu_usage_seconds_total{container!="",container!="POD"}[%[2]s])))`, group, window)
	}
	ksm := func(family, selector string) string {
		return fmt.Sprintf(`(max by (%[1]s) (kube_pod_container_%[2]s%[3]s) or max by (%[1]s) (kube_pod_init_container_%[2]s%[4]s))`,
			group, family, selector, sidecarSelector(selector))
	}
	working := `container_memory_working_set_bytes{container!="",container!="POD"}`
	at := func(query string) ([]storeSample, error) { return s.Metrics.vectorAt(ctx, query, end) }

	var out AppPods
	// Every pod active at its start or at a scrape of the load up to its end, so a pod replaced
	// during it still counts.
	podQuery := fmt.Sprintf(`max by (%s, namespace, pod, tenant_id, project) (%s)`, by, pods)
	atStart, err := s.Metrics.vectorAt(ctx, podQuery, start)
	if err != nil {
		return AppPods{}, err
	}
	during, err := s.Metrics.rangeMax(ctx, podQuery, alignedTo(spanned), end, CadvisorScrapeInterval)
	if err != nil {
		return AppPods{}, err
	}
	seen := map[AppPod]bool{}
	for _, sm := range append(atStart, during...) {
		p := AppPod{Cluster: sm.Metric[by], Namespace: sm.Metric["namespace"], Pod: sm.Metric["pod"], TenantID: sm.Metric["tenant_id"], Project: sm.Metric["project"]}
		if p.Pod == "" || seen[p] {
			continue
		}
		seen[p] = true
		out.Pods = append(out.Pods, p)
	}
	slices.SortFunc(out.Pods, func(a, b AppPod) int {
		return strings.Compare(a.Cluster+"/"+a.Namespace+"/"+a.Pod, b.Cluster+"/"+b.Namespace+"/"+b.Pod)
	})

	queries := []struct {
		read func() ([]storeSample, error)
		set  func(*ContainerUsage, float64)
	}{
		// Every container of the pods, with requests or without.
		{func() ([]storeSample, error) {
			return at(fmt.Sprintf(`max by (%[1]s, tenant_id, project) (%[2]s %[3]s)`, group, ksm("info", ""), keep))
		}, func(*ContainerUsage, float64) {}},
		{func() ([]storeSample, error) {
			return at(fmt.Sprintf(`max by (%[1]s, tenant_id, project) (%[2]s %[3]s)`, group, ksm("resource_requests", `{resource="cpu"}`), keep))
		}, func(c *ContainerUsage, v float64) { c.CPURequestCores = &v }},
		{func() ([]storeSample, error) {
			return at(fmt.Sprintf(`max by (%[1]s, tenant_id, project) (%[2]s %[3]s)`, group, ksm("resource_requests", `{resource="memory"}`), keep))
		}, func(c *ContainerUsage, v float64) { c.MemoryRequestBytes = &v }},
		{func() ([]storeSample, error) {
			return at(fmt.Sprintf(`max by (%[1]s, tenant_id, project) (%[2]s %[3]s)`, group, cpu(span), keep))
		}, func(c *ContainerUsage, v float64) { c.CPUAvgCores = &v }},
		// The peak: a rate every scrape up to the end of the load, from the first whose window
		// lies inside it.
		{func() ([]storeSample, error) {
			if spanned < CPUPeakRateWindow {
				return nil, nil
			}
			return s.Metrics.rangeMax(ctx, fmt.Sprintf(`max by (%[1]s, tenant_id, project) (%[2]s %[3]s)`, group, cpu(promSeconds(CPUPeakRateWindow)), keep),
				alignedTo(spanned-CPUPeakRateWindow), end, CadvisorScrapeInterval)
		}, func(c *ContainerUsage, v float64) { c.CPUPeakCores = &v }},
		// Raw samples inside the load: no lookback reaches before it.
		{func() ([]storeSample, error) {
			return at(fmt.Sprintf(`max by (%[1]s, tenant_id, project) (max by (%[1]s) (max_over_time(%[2]s[%[3]s])) %[4]s)`, group, working, span, keep))
		}, func(c *ContainerUsage, v float64) { c.MemoryMaxBytes = &v }},
		{func() ([]storeSample, error) {
			return at(fmt.Sprintf(`max by (%[1]s, tenant_id, project) (sum by (%[1]s) (max by (%[1]s, id) (count_over_time(%[2]s[%[3]s]))) %[4]s)`, group, working, span, keep))
		}, func(c *ContainerUsage, v float64) { c.Samples = &v }},
		{func() ([]storeSample, error) {
			return at(fmt.Sprintf(`max by (%[1]s, tenant_id, project) (sum by (%[1]s) (max by (%[1]s, id, cpu) (count_over_time(container_cpu_usage_seconds_total{container!="",container!="POD"}[%[2]s]))) %[3]s)`, group, span, keep))
		}, func(c *ContainerUsage, v float64) { c.CPUSamples = &v }},
	}
	type key struct{ cluster, namespace, pod, container string }
	found := map[key]*ContainerUsage{}
	var order []key
	for i, q := range queries {
		samples, err := q.read()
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
				// Only the info series makes a container: a series of another query without
				// it is a pod that is gone.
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

// sidecarSelector limits an init container series to the sidecar: an ordinary init container
// has stopped before the load and uses nothing.
func sidecarSelector(selector string) string {
	match := fmt.Sprintf(`container=%q`, SidecarContainer)
	if selector == "" {
		return "{" + match + "}"
	}
	return strings.TrimSuffix(selector, "}") + "," + match + "}"
}

// promSeconds is a PromQL duration of whole seconds, rounded down, and never zero: a window
// never reaches past the span it measures.
func promSeconds(d time.Duration) string {
	return fmt.Sprintf("%ds", max(int64(d/time.Second), 1))
}
