// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sampleReport() Report {
	cfg, _ := ConfigFromEnv(envOf(nil))
	ok, breached := healthyStep(10), healthyStep(25)
	ok.WithinSLO = true
	breached.Breaches = []string{"time to ACTIVE p95 20m0s > 15m0s"}
	breached.Saturation = &Saturation{Resource: "schedulable capacity (pods Pending)", Cluster: "cell-0", Detail: "4 pods Pending on cell-0"}
	return Report{
		StartedAt: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC), EndedAt: time.Date(2026, 12, 19, 11, 0, 0, 0, time.UTC),
		Config: cfg, Steps: []StepResult{ok, breached}, MaxAppsWithinSLO: 10, StopReason: StopSLOBreach + " at 25 apps",
		FirstSaturation: breached.Saturation, CostUSD: 2.4, CostHourlyUSD: 2.4,
		Cleanup: CleanupResult{ProjectsDeleted: 25, TenantsDeleted: 5, Complete: true},
	}
}

func TestWriteReport_KeepsTheJSONAndASummary(t *testing.T) {
	dir := t.TempDir()
	if err := WriteReport(dir, sampleReport()); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "capacity.json"))
	if err != nil {
		t.Fatal(err)
	}
	var back struct {
		Steps []struct {
			Apps int `json:"apps"`
		} `json:"steps"`
		Model []Limit `json:"capacity_model"`
		Max   int     `json:"max_apps_within_slo"`
	}
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if len(back.Steps) != 2 || back.Max != 10 || len(back.Model) != len(CapacityModel(nil)) {
		t.Errorf("capacity.json: %d steps, max %d, %d limits", len(back.Steps), back.Max, len(back.Model))
	}
	summary, err := os.ReadFile(filepath.Join(dir, "summary.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"10 apps within every objective", "slo breach at 25 apps", "schedulable capacity (pods Pending) on cell-0",
		"| 25 |", "time to ACTIVE p95 20m0s > 15m0s", "US$ 2.40", "25 projects and 5 tenants deleted",
		"| compute | app pods per cell |", "infra-live:tests/preprod_cells_fit_validation_apps_test.sh",
	} {
		if !strings.Contains(string(summary), want) {
			t.Errorf("the summary lacks %q:\n%s", want, summary)
		}
	}
}

func TestWriteReport_ACleanupThatLeftSomethingIsTheFirstThingSaid(t *testing.T) {
	dir := t.TempDir()
	report := sampleReport()
	report.Cleanup = CleanupResult{Left: []string{"tenant tenant-3: HTTP 500"}}
	if err := WriteReport(dir, report); err != nil {
		t.Fatal(err)
	}
	summary, _ := os.ReadFile(filepath.Join(dir, "summary.md"))
	lines := strings.Split(string(summary), "\n")
	if !strings.Contains(strings.Join(lines[:4], "\n"), "tenant tenant-3: HTTP 500") {
		t.Errorf("what the clean-up left is not at the top:\n%s", summary)
	}
}

// The summary shows where the run's tenants and app pods ran at each step, so a run that
// measured one cell says so on its first page (#980).
func TestSummaryShowsTheTenantsAndAppPodsOfEachCellPerStep(t *testing.T) {
	report := Report{Steps: []StepResult{{Apps: 10, Cells: []CellPlacement{
		{Cell: "cell-0", Tenants: 2, AppPods: 12, CPUFree: 1.25},
		{Cell: "cell-1", Tenants: 1, AppPods: 8, CPUFree: 3.5},
	}}}}

	summary := RenderSummary(report)

	for _, row := range []string{"| 10 | cell-0 | 2 | 12 | 1.25 |", "| 10 | cell-1 | 1 | 8 | 3.50 |"} {
		if !strings.Contains(summary, row) {
			t.Errorf("summary lacks %q:\n%s", row, summary)
		}
	}
}

func TestRenderSummary_NamesTheCommitAndTheProjectedSidecar(t *testing.T) {
	containers := []ContainerUsage{
		measured("cell-0", "p1", "app", "t1", 0.1, 64<<20, 0.01, 0.02, 40<<20),
		measured("cell-0", "p2", "app", "t1", 0.1, 64<<20, 0.50, 0.60, 50<<20),
	}
	containers[1].MemoryMaxBytes = nil
	f := Footprint(podsOf(containers), expect(cell0, RunningApp{"t1", "app-p1"}, RunningApp{"t1", "app-p2"}))
	out := RenderSummary(Report{Commit: "0123456789abcdef0123456789abcdef01234567", Steps: []StepResult{{Apps: 2, Footprint: &f}}})
	for _, want := range []string{
		"Commit: `0123456789abcdef0123456789abcdef01234567`",
		"| CPU peak, highest 4m0s rate (cores) |",
		"| 2 | 2 | app | 2 | 0.0100 / 0.5000 / 0.5000 (2) | 0.0200 / 0.6000 / 0.6000 (2) | 40.0 / 40.0 / 40.0 (1) | no: 2 of 2 pods have no inflight-proxy",
		"1 of 2 app containers have no memory max",
		"| 2 | 2 | inflight-proxy | 0 | n/a | n/a | n/a |",
		"| 2 | cell-0 | 2 | 0 | 2 | 0.220 | 192.0 | 0.020 | 64.0 |",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the summary lacks %q:\n%s", want, out)
		}
	}
}
