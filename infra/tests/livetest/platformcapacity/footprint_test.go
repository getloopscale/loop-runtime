// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func f64(v float64) *float64 { return &v }

func measured(cluster, pod, container, tenant string, cpuReq, memReq, avg, peak, mem float64) ContainerUsage {
	return ContainerUsage{Cluster: cluster, Namespace: "ns-" + pod, Pod: pod, Container: container, TenantID: tenant,
		CPURequestCores: cpuReq, MemoryRequestBytes: memReq, CPUAvgCores: f64(avg), CPUPeakCores: f64(peak), MemoryMaxBytes: f64(mem)}
}

const oneMiB = 1 << 20

// A pod with the sidecar counts what it measured; a pod without gets the sidecar's request
// added as a projection, and the step is not a proof.
func TestFootprintCountsTheSidecarAndProjectsItWhereItIsMissing(t *testing.T) {
	tenants := []Tenant{{TenantID: "t1"}, {TenantID: "t2"}}
	containers := []ContainerUsage{
		measured("cell-0", "p1", "app", "t1", 0.1, 128*oneMiB, 0.02, 0.05, 60*oneMiB),
		measured("cell-0", "p1", SidecarContainer, "t1", 0.01, 32*oneMiB, 0.004, 0.009, 16*oneMiB),
		measured("cell-1", "p2", "app", "t2", 0.1, 128*oneMiB, 0.03, 0.06, 70*oneMiB),
		// Another tenant's pod and a pod off the cells do not count.
		measured("cell-1", "p3", "app", "someone-else", 1, 1024*oneMiB, 1, 1, 1024*oneMiB),
		measured("core", "p4", "app", "t1", 1, 1024*oneMiB, 1, 1, 1024*oneMiB),
	}
	f := Footprint(containers, tenants)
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

func TestFootprintIsAProofOnlyWhenEverySidecarRanAndEveryContainerWasMeasured(t *testing.T) {
	tenants := []Tenant{{TenantID: "t1"}}
	whole := []ContainerUsage{
		measured("cell-0", "p1", "app", "t1", 0.1, 128*oneMiB, 0.02, 0.05, 60*oneMiB),
		measured("cell-0", "p1", SidecarContainer, "t1", 0.01, 32*oneMiB, 0.004, 0.009, 16*oneMiB),
	}
	if f := Footprint(whole, tenants); !f.Proof || f.NotProof != nil {
		t.Errorf("every pod with its sidecar measured: proof %v, %q", f.Proof, f.NotProof)
	}
	unmeasured := append([]ContainerUsage(nil), whole...)
	unmeasured[1].MemoryMaxBytes = nil
	if f := Footprint(unmeasured, tenants); f.Proof || f.Sidecar.Unmeasured != 1 || !strings.Contains(strings.Join(f.NotProof, ";"), "1 containers have no usage") {
		t.Errorf("a sidecar with no usage: proof %v, unmeasured %d, %q", f.Proof, f.Sidecar.Unmeasured, f.NotProof)
	}
	if f := Footprint(nil, tenants); f.Proof || f.Pods != 0 || !strings.Contains(strings.Join(f.NotProof, ";"), "no app pod") {
		t.Errorf("nothing measured: proof %v, %q", f.Proof, f.NotProof)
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

// AppContainers asks the store for each container of the tenant app pods: the containers
// from kube_pod_container_info, their requests, and their usage over the window.
func TestAppContainersReadsEachContainerFromTheStore(t *testing.T) {
	var queries []string
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		queries = append(queries, q)
		series := func(container string, v float64) string {
			return fmt.Sprintf(`{"metric":{"cluster":"cell-0","namespace":"ns","pod":"p1","container":%q,"tenant_id":"t1"},"value":[1,"%g"]}`, container, v)
		}
		var result []string
		switch {
		case strings.HasPrefix(q, "max by") && strings.Contains(q, "kube_pod_container_info"):
			result = []string{series("app", 1), series(SidecarContainer, 1)}
		case strings.Contains(q, `resource="cpu"`):
			result = []string{series("app", 0.1), series(SidecarContainer, 0.01)}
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
	got, err := s.AppContainers(context.Background(), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("containers = %+v, want the app and the sidecar of p1", got)
	}
	app, sidecar := got[0], got[1]
	if app.Container != "app" || app.CPURequestCores != 0.1 || *app.CPUAvgCores != 0.02 || *app.CPUPeakCores != 0.05 || *app.MemoryMaxBytes != 60*oneMiB {
		t.Errorf("app = %+v", app)
	}
	if sidecar.Container != SidecarContainer || sidecar.MemoryRequestBytes != 32*oneMiB || sidecar.MemoryMaxBytes != nil {
		t.Errorf("sidecar = %+v, want its requests and no memory usage", sidecar)
	}
	for _, q := range queries {
		usage := strings.Contains(q, "container_cpu_usage_seconds_total") || strings.Contains(q, "container_memory_working_set_bytes")
		if usage && !strings.Contains(q, "[300s") {
			t.Errorf("a usage query does not span the 5 minute window: %s", q)
		}
		if !strings.Contains(q, "loop_runtime_pod:kube_pod_labels:max") {
			t.Errorf("a query is not limited to the pods of tenant apps: %s", q)
		}
	}
	if _, err := (ClusterSampler{}).AppContainers(context.Background(), time.Minute); err == nil {
		t.Error("no metrics store answered containers")
	}
}
