// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func f64(v float64) *float64 { return &v }

func measured(cluster, pod, container, tenant string, cpuReq, memReq, avg, peak, mem float64) ContainerUsage {
	return ContainerUsage{Cluster: cluster, Namespace: "ns-" + pod, Pod: pod, Container: container, TenantID: tenant, Project: "app-" + pod,
		CPURequestCores: f64(cpuReq), MemoryRequestBytes: f64(memReq), CPUAvgCores: f64(avg), CPUPeakCores: f64(peak), MemoryMaxBytes: f64(mem)}
}

// podsOf is the pods the containers belong to, as the store lists them.
func podsOf(containers []ContainerUsage) AppPods {
	seen := map[string]bool{}
	out := AppPods{Containers: containers}
	for _, c := range containers {
		k := c.Cluster + "/" + c.Namespace + "/" + c.Pod
		if !seen[k] {
			seen[k] = true
			out.Pods = append(out.Pods, AppPod{Cluster: c.Cluster, Namespace: c.Namespace, Pod: c.Pod, TenantID: c.TenantID, Project: c.Project})
		}
	}
	return out
}

const oneMiB = 1 << 20

// A five minute load, long enough for every measure.
var fiveMinutes = LoadWindow{End: time.Date(2026, 12, 24, 12, 5, 0, 0, time.UTC), Duration: 5 * time.Minute}

// expect is what a step's footprint is checked against: its running apps and its cells.
func expect(cells int, apps ...RunningApp) FootprintExpectation {
	return FootprintExpectation{Apps: apps, Cells: cells, Window: fiveMinutes}
}

func whole(cluster, pod, tenant string) []ContainerUsage {
	return []ContainerUsage{
		measured(cluster, pod, "app", tenant, 0.1, 128*oneMiB, 0.02, 0.05, 60*oneMiB),
		measured(cluster, pod, SidecarContainer, tenant, 0.01, 32*oneMiB, 0.004, 0.009, 16*oneMiB),
	}
}

// A pod with the sidecar counts what it measured; a pod without gets the sidecar's request
// added as a projection, and the step is not a proof.
func TestFootprintCountsTheSidecarAndProjectsItWhereItIsMissing(t *testing.T) {
	containers := []ContainerUsage{
		measured("cell-0", "p1", "app", "t1", 0.1, 128*oneMiB, 0.02, 0.05, 60*oneMiB),
		measured("cell-0", "p1", SidecarContainer, "t1", 0.01, 32*oneMiB, 0.004, 0.009, 16*oneMiB),
		measured("cell-1", "p2", "app", "t2", 0.1, 128*oneMiB, 0.03, 0.06, 70*oneMiB),
		// Another tenant's pod and a pod off the cells do not count.
		measured("cell-1", "p3", "app", "someone-else", 1, 1024*oneMiB, 1, 1, 1024*oneMiB),
		measured("core", "p4", "app", "t1", 1, 1024*oneMiB, 1, 1, 1024*oneMiB),
	}
	f := Footprint(podsOf(containers), expect(2, RunningApp{"t1", "app-p1"}, RunningApp{"t2", "app-p2"}))
	if f.Pods != 2 || f.App.Containers != 2 || f.Sidecar.Containers != 1 {
		t.Fatalf("pods %d, app containers %d, sidecars %d; want 2, 2, 1", f.Pods, f.App.Containers, f.Sidecar.Containers)
	}
	if f.Sidecar.MemoryMaxBytes.Max != 16*oneMiB || f.App.CPUPeakCores.Max != 0.06 {
		t.Errorf("sidecar memory max %v, app CPU peak max %v", f.Sidecar.MemoryMaxBytes.Max, f.App.CPUPeakCores.Max)
	}
	if len(f.Cells) != 2 {
		t.Fatalf("cells = %+v", f.Cells)
	}
	c0, c1 := f.Cells[0], f.Cells[1]
	if c0.Cell != "cell-0" || c0.PodsWithSidecar != 1 || c0.PodsWithProjectedSidecar != 0 || c0.MemoryRequestedBytes != 160*oneMiB || c0.CPURequestedCores != 0.11 {
		t.Errorf("cell-0 = %+v, want one pod with its sidecar measured, 0.11 cores and 160 MiB", c0)
	}
	if c1.Cell != "cell-1" || c1.PodsWithProjectedSidecar != 1 || c1.ProjectedMemoryBytes != SidecarMemoryRequestBytes ||
		c1.ProjectedCPUCores != SidecarCPURequestCores || c1.MemoryRequestedBytes != 160*oneMiB || c1.CPURequestedCores != 0.11 {
		t.Errorf("cell-1 = %+v, want one pod with the sidecar projected, 0.11 cores and 160 MiB", c1)
	}
	if f.Proof || len(f.NotProof) != 1 || !strings.Contains(f.NotProof[0], "1 of 2 pods have no inflight-proxy") {
		t.Errorf("proof %v, not proof %q", f.Proof, f.NotProof)
	}
}

func notProof(t *testing.T, f StepFootprint, want string) {
	t.Helper()
	if f.Proof || !strings.Contains(strings.Join(f.NotProof, "; "), want) {
		t.Errorf("proof %v, not proof %q, want a reason with %q", f.Proof, f.NotProof, want)
	}
}

func TestFootprintIsAProofOnlyWhenEverySidecarRanAndEveryContainerWasMeasured(t *testing.T) {
	one := expect(1, RunningApp{"t1", "app-p1"})
	if f := Footprint(podsOf(whole("cell-0", "p1", "t1")), one); !f.Proof || f.NotProof != nil {
		t.Errorf("every pod with its sidecar measured: proof %v, %q", f.Proof, f.NotProof)
	}
	unmeasured := whole("cell-0", "p1", "t1")
	unmeasured[1].MemoryMaxBytes = nil
	f := Footprint(podsOf(unmeasured), one)
	notProof(t, f, "1 of 1 inflight-proxy containers have no memory max")
	if f.Sidecar.MemoryMaxBytes.Count != 0 || f.Sidecar.CPUAvgCores.Count != 1 {
		t.Errorf("a sidecar with no memory still counts its CPU: %+v", f.Sidecar)
	}
	notProof(t, Footprint(AppPods{}, one), "no app pod")
}

// The footprint is a proof only of the whole run: every running app has a pod with an app
// container, every pod listed has one, and every cell holds some of the pods.
func TestFootprintIsNoProofOfAnIncompleteRun(t *testing.T) {
	two := podsOf(append(whole("cell-0", "p1", "t1"), whole("cell-1", "p2", "t2")...))
	both := expect(2, RunningApp{"t1", "app-p1"}, RunningApp{"t2", "app-p2"})
	if f := Footprint(two, both); !f.Proof {
		t.Fatalf("the whole run: %q", f.NotProof)
	}
	notProof(t, Footprint(two, expect(2, RunningApp{"t1", "app-p1"}, RunningApp{"t2", "app-p2"}, RunningApp{"t2", "app-p9"})),
		"1 of 3 running apps have no pod measured")
	notProof(t, Footprint(two, expect(3, RunningApp{"t1", "app-p1"}, RunningApp{"t2", "app-p2"})), "1 of 3 cells hold none")

	// A pod the store lists with no container, and a pod with only its sidecar.
	missing := two
	missing.Pods = append(append([]AppPod(nil), two.Pods...), AppPod{Cluster: "cell-0", Namespace: "ns-p3", Pod: "p3", TenantID: "t1", Project: "app-p1"})
	notProof(t, Footprint(missing, both), "1 of 3 pods have no app container")
	lone := podsOf(append(whole("cell-0", "p1", "t1"), whole("cell-1", "p2", "t2")[1]))
	notProof(t, Footprint(lone, both), "1 of 2 pods have no app container")
}

// A request the store has no series for is not a request of zero.
func TestFootprintIsNoProofWithoutTheRequests(t *testing.T) {
	containers := whole("cell-0", "p1", "t1")
	containers[1].CPURequestCores, containers[1].MemoryRequestBytes = nil, nil
	f := Footprint(podsOf(containers), expect(1, RunningApp{"t1", "app-p1"}))
	notProof(t, f, "1 containers have no CPU request series")
	notProof(t, f, "1 containers have no memory request series")
	if c := f.Cells[0]; c.CPURequestedCores != 0.1 || c.MemoryRequestedBytes != 128*oneMiB {
		t.Errorf("cell = %+v, want only the app's requests", c)
	}
}

// A load too short to measure is no proof: the mean needs two scrapes, the peak a rate window.
func TestFootprintIsNoProofOfAShortLoad(t *testing.T) {
	e := expect(1, RunningApp{"t1", "app-p1"})
	e.Window.Duration = 90 * time.Second
	notProof(t, Footprint(podsOf(whole("cell-0", "p1", "t1")), e), "shorter than the 2m0s")
	e.Window.Duration = 4 * time.Minute
	notProof(t, Footprint(podsOf(whole("cell-0", "p1", "t1")), e), "CPU peak")
	e.Window.Duration = 5 * time.Minute
	if f := Footprint(podsOf(whole("cell-0", "p1", "t1")), e); !f.Proof {
		t.Errorf("a five minute load: %q", f.NotProof)
	}
}

// Each measure has its own count: a container missing one keeps the others.
func TestFootprintCountsEachMeasureOnItsOwn(t *testing.T) {
	containers := []ContainerUsage{
		measured("cell-0", "p1", "app", "t1", 0.1, 128*oneMiB, 0.01, 0.02, 60*oneMiB),
		measured("cell-0", "p2", "app", "t1", 0.1, 128*oneMiB, 0.50, 0.60, 70*oneMiB),
	}
	containers[1].MemoryMaxBytes = nil
	f := Footprint(podsOf(containers), expect(1, RunningApp{"t1", "app-p1"}, RunningApp{"t1", "app-p2"}))
	if f.App.CPUAvgCores.Count != 2 || f.App.CPUAvgCores.Max != 0.50 || f.App.MemoryMaxBytes.Count != 1 {
		t.Errorf("app = %+v, want the CPU of both and the memory of one", f.App)
	}
}

func TestDistributionReadsNearestRanks(t *testing.T) {
	var values []float64
	for i := 1; i <= 20; i++ {
		values = append(values, float64(i))
	}
	if d := distribute(values); d.Count != 20 || d.P50 != 10 || d.P95 != 19 || d.Max != 20 {
		t.Errorf("distribution = %+v", d)
	}
	if d := distribute(nil); d.Count != 0 {
		t.Errorf("no value = %+v", d)
	}
}

// AppContainers asks the store for the tenant app pods and each of their containers, every
// query evaluated at the end of the load, with requests deduplicated across exporters and
// usage across cAdvisor's series of one container.
func TestAppContainersReadsEachContainerFromTheStore(t *testing.T) {
	var queries, times []string
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		queries, times = append(queries, q), append(times, r.URL.Query().Get("time"))
		series := func(container string, v float64) string {
			return fmt.Sprintf(`{"metric":{"cluster":"cell-0","namespace":"ns","pod":"p1","container":%q,"tenant_id":"t1","project":"web"},"value":[1,"%g"]}`, container, v)
		}
		var result []string
		switch {
		case strings.HasPrefix(q, "max by (cluster, namespace, pod, tenant_id, project) ("):
			result = []string{`{"metric":{"cluster":"cell-0","namespace":"ns","pod":"p1","tenant_id":"t1","project":"web"},"value":[1,"1"]}`}
		case strings.Contains(q, "kube_pod_container_info"):
			result = []string{series("app", 1), series(SidecarContainer, 1)}
		case strings.Contains(q, `resource="cpu"`):
			result = []string{series("app", 0.1)}
		case strings.Contains(q, `resource="memory"`):
			result = []string{series("app", 128*oneMiB), series(SidecarContainer, 32*oneMiB)}
		case strings.Contains(q, "max_over_time") && strings.Contains(q, "cpu"):
			// A container the info series does not know is a pod that is gone.
			result = []string{series("app", 0.05), series(SidecarContainer, 0.009), `{"metric":{"cluster":"cell-0","namespace":"ns","pod":"gone","container":"app","tenant_id":"t1"},"value":[1,"9"]}`}
		case strings.Contains(q, "rate(container_cpu_usage_seconds_total"):
			result = []string{series("app", 0.02), series(SidecarContainer, 0.004)}
		case strings.Contains(q, "container_memory_working_set_bytes"):
			result = []string{series("app", 60*oneMiB)}
		}
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[%s]}}`, strings.Join(result, ","))
	}))
	defer store.Close()
	s := ClusterSampler{Metrics: &MetricsStore{URL: store.URL, Client: store.Client(), ClusterLabel: "cluster"}}
	got, err := s.AppContainers(context.Background(), fiveMinutes)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Pods) != 1 || got.Pods[0] != (AppPod{Cluster: "cell-0", Namespace: "ns", Pod: "p1", TenantID: "t1", Project: "web"}) {
		t.Errorf("pods = %+v", got.Pods)
	}
	if len(got.Containers) != 2 {
		t.Fatalf("containers = %+v, want the app and the sidecar of p1", got.Containers)
	}
	app, sidecar := got.Containers[0], got.Containers[1]
	if app.Container != "app" || *app.CPURequestCores != 0.1 || *app.CPUAvgCores != 0.02 || *app.CPUPeakCores != 0.05 || *app.MemoryMaxBytes != 60*oneMiB {
		t.Errorf("app = %+v", app)
	}
	if sidecar.Container != SidecarContainer || sidecar.CPURequestCores != nil || *sidecar.MemoryRequestBytes != 32*oneMiB || sidecar.MemoryMaxBytes != nil {
		t.Errorf("sidecar = %+v, want no CPU request, its memory request and no memory usage", sidecar)
	}
	end := strconv.FormatInt(fiveMinutes.End.Unix(), 10)
	for i, q := range queries {
		if times[i] != end {
			t.Errorf("a query is evaluated at %q, not at the end of the load (%s): %s", times[i], end, q)
		}
		if !strings.Contains(q, "loop_runtime_pod:kube_pod_labels:max") {
			t.Errorf("a query is not limited to the pods of tenant apps: %s", q)
		}
		switch {
		case strings.Contains(q, "kube_pod_container_resource_requests") || strings.Contains(q, "kube_pod_container_info"):
			if !strings.Contains(q, "max by (cluster, namespace, pod, container) (kube_pod_container") {
				t.Errorf("a kube-state-metrics query adds the series of two exporters: %s", q)
			}
		case strings.Contains(q, "container_memory_working_set_bytes"):
			if !strings.Contains(q, "max by (cluster, namespace, pod, container) (container_memory_working_set_bytes") || !strings.Contains(q, "[300s:60s]") {
				t.Errorf("the working set adds two series of one container, or does not span the load: %s", q)
			}
		case strings.Contains(q, "max_over_time"):
			if !strings.Contains(q, "max by (cluster, namespace, pod, container, id) (rate(container_cpu_usage_seconds_total{container!=\"\",container!=\"POD\"}[240s]))") || !strings.Contains(q, "[60s:60s]") {
				t.Errorf("the CPU peak is not the highest 4m rate inside the load: %s", q)
			}
		case strings.Contains(q, "container_cpu_usage_seconds_total"):
			if !strings.Contains(q, "max by (cluster, namespace, pod, container, id) (rate(container_cpu_usage_seconds_total{container!=\"\",container!=\"POD\"}[300s]))") {
				t.Errorf("the CPU mean does not span the load: %s", q)
			}
		}
	}
	if _, err := (ClusterSampler{}).AppContainers(context.Background(), fiveMinutes); err == nil {
		t.Error("no metrics store answered containers")
	}
}
