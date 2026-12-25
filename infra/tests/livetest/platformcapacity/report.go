// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// WriteReport writes the run to dir: capacity.json, the whole report with the capacity
// model, and summary.md, the step table and the verdict for a person to read.
func WriteReport(dir string, report Report) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("the report's directory: %w", err)
	}
	raw, err := json.MarshalIndent(struct {
		Report
		Model []Limit `json:"capacity_model"`
	}{report, CapacityModel(report.NodePools)}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode the report: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "capacity.json"), raw, 0o644); err != nil {
		return fmt.Errorf("write capacity.json: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "summary.md"), []byte(RenderSummary(report)), 0o644); err != nil {
		return fmt.Errorf("write summary.md: %w", err)
	}
	return nil
}

// RenderSummary renders the run in Markdown: what the clean-up left first, then the verdict,
// the steps and the capacity model.
func RenderSummary(r Report) string {
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	line("## Platform capacity")
	line("")
	line("- Commit: `%s`.", r.Commit)
	if !r.Cleanup.Complete {
		line("**The clean-up did not finish. Left behind:** %s", strings.Join(r.Cleanup.Left, "; "))
		line("")
	}
	line("- Supported: **%d apps within every objective**.", r.MaxAppsWithinSLO)
	line("- Stopped: %s.", r.StopReason)
	if s := r.FirstSaturation; s != nil {
		where := ""
		if s.Cluster != "" {
			where = " on " + s.Cluster
		}
		line("- First saturated: **%s%s** (%s).", s.Resource, where, s.Detail)
	} else {
		line("- First saturated: nothing reached its threshold.")
	}
	line("- Estimated cost of the clusters while it ran: US$ %.2f (US$ %.2f an hour at the end; EC2 on demand and EKS control planes, an upper bound for Spot nodes, without load balancers, NAT, RDS or traffic).", r.CostUSD, r.CostHourlyUSD)
	if len(r.UnpricedTypes) > 0 {
		line("- Priced at the default: %s.", strings.Join(r.UnpricedTypes, ", "))
	}
	line("- Clean-up: %d projects and %d tenants deleted.", r.Cleanup.ProjectsDeleted, r.Cleanup.TenantsDeleted)
	line("- Ran from %s to %s (%s).", r.StartedAt.Format(time.RFC3339), r.EndedAt.Format(time.RFC3339), r.EndedAt.Sub(r.StartedAt).Round(time.Second))
	line("")
	line("| apps | running | tenants | deploys ok | time to ACTIVE p50 / p95 / p99 | edge rps | edge p50 / p95 / p99 | edge errors | nodes | most requested | cost so far | verdict |")
	line("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |")
	for _, s := range r.Steps {
		verdict := "within objectives"
		switch {
		case s.Aborted != "":
			verdict = "stopped: " + s.Aborted
		case len(s.Breaches) > 0:
			verdict = "breach: " + strings.Join(s.Breaches, "; ")
		}
		line("| %d | %d | %d | %d of %d | %s / %s / %s | %.0f | %s / %s / %s | %.2f%% | %d | %s | US$ %.2f | %s |",
			s.Apps, s.Running, s.Tenants, s.DeploySucceeded, s.Deploys,
			round(s.TimeToActive.P50), round(s.TimeToActive.P95), round(s.TimeToActive.P99),
			s.Edge.AchievedRPS, ms(s.Edge.Latency.P50), ms(s.Edge.Latency.P95), ms(s.Edge.Latency.P99),
			s.Edge.ErrorRate*100, s.Nodes, mostRequested(s.Clusters), s.CumulativeCostUSD, verdict)
	}
	for _, s := range r.Steps {
		if len(s.DeployFailures) > 0 {
			line("")
			line("Failed deploys at %d apps: %v. Examples: %s", s.Apps, s.DeployFailures, strings.Join(s.FailureExamples, "; "))
		}
	}
	var path []string
	for _, s := range r.Steps {
		for _, m := range s.DeployPath {
			value := m.Note
			if m.Value != nil {
				value = strconv.FormatFloat(*m.Value, 'g', 4, 64)
			}
			path = append(path, fmt.Sprintf("| %d | %s | %s |", s.Apps, m.Name, value))
		}
	}
	if len(path) > 0 {
		line("")
		line("### Deploy path over each step (metrics store)")
		line("")
		line("| apps | measure | value |")
		line("| --- | --- | --- |")
		for _, p := range path {
			line("%s", p)
		}
	}
	var cells []string
	for _, s := range r.Steps {
		for _, c := range s.Cells {
			cells = append(cells, fmt.Sprintf("| %d | %s | %d | %d | %.2f |", s.Apps, c.Cell, c.Tenants, c.AppPods, c.CPUFree))
		}
	}
	if len(cells) > 0 {
		line("")
		line("### The run's tenants and app pods per cell, after each step")
		line("")
		line("| apps | cell | tenants | app pods | CPU free (cores) |")
		line("| --- | --- | --- | --- | --- |")
		for _, c := range cells {
			line("%s", c)
		}
	}
	renderFootprints(line, r.Steps)
	line("")
	line("### Capacity model (from the configuration; the run above confirms or refutes it)")
	line("")
	line("| tier | limit | value | bounds | source | label |")
	line("| --- | --- | --- | --- | --- | --- |")
	for _, l := range CapacityModel(r.NodePools) {
		line("| %s | %s | %s | %s | %s | %s |", l.Tier, l.Limit, l.Value, l.Bound, l.Source, l.Label)
	}
	return b.String()
}

func round(d time.Duration) string { return d.Round(time.Second).String() }

func ms(d time.Duration) string { return d.Round(time.Millisecond).String() }

// mostRequested names the cluster resource with the highest share requested.
func mostRequested(clusters []ClusterSample) string {
	best, name := -1.0, "n/a"
	for _, c := range clusters {
		for _, r := range []struct {
			what       string
			used, room float64
		}{{"CPU", c.CPURequested, c.CPUAllocatable}, {"memory", c.MemoryRequested, c.MemoryAllocatable}, {"pods", float64(c.PodsRunning), float64(c.PodsAllocatable)}} {
			if r.room > 0 && r.used/r.room > best {
				best, name = r.used/r.room, fmt.Sprintf("%s %s %.0f%%", c.Name, r.what, r.used/r.room*100)
			}
		}
	}
	return name
}

// renderFootprints writes the CPU and memory of the app pods per step: the app and the in-flight
// sidecar apart, and the requests per cell with the sidecar's projection named.
func renderFootprints(line func(string, ...any), steps []StepResult) {
	var rows, cells []string
	var peak time.Duration
	for _, s := range steps {
		f := s.Footprint
		if f == nil {
			continue
		}
		proof := "yes"
		if !f.Proof {
			proof = "no: " + strings.Join(f.NotProof, "; ")
		}
		if f.Error != "" {
			proof += " (" + f.Error + ")"
		}
		for _, role := range []struct {
			name string
			c    ContainerFootprint
		}{{"app", f.App}, {SidecarContainer, f.Sidecar}} {
			rows = append(rows, fmt.Sprintf("| %d | %d | %s | %d | %s | %s | %s | %s |", s.Apps, f.Pods, role.name, role.c.Containers,
				coreSpread(role.c.CPUAvgCores), coreSpread(role.c.CPUPeakCores), mib(role.c.MemoryMaxBytes), proof))
			peak = f.CPUPeakWindow
		}
		for _, c := range f.Cells {
			cells = append(cells, fmt.Sprintf("| %d | %s | %d | %d | %d | %.3f | %.1f | %.3f | %.1f |", s.Apps, c.Cell, c.Pods, c.PodsWithSidecar,
				c.PodsWithProjectedSidecar, c.CPURequestedCores, c.MemoryRequestedBytes/(1<<20), c.ProjectedCPUCores, c.ProjectedMemoryBytes/(1<<20)))
		}
	}
	if len(rows) == 0 {
		return
	}
	line("")
	line("### App pods over each step's load, per container (p50 / p95 / max, and how many containers each was measured on)")
	line("")
	line("| apps | pods | container | containers | CPU mean (cores) | CPU peak, highest %s rate (cores) | memory max (MiB) | counts as proof |", peak)
	line("| --- | --- | --- | --- | --- | --- | --- | --- |")
	for _, r := range rows {
		line("%s", r)
	}
	line("")
	line("### Requests of the run's app pods per cell, sidecar included (projected where a pod has none)")
	line("")
	line("| apps | cell | pods | with sidecar | sidecar projected | CPU requested | memory requested (MiB) | of it projected CPU | of it projected memory (MiB) |")
	line("| --- | --- | --- | --- | --- | --- | --- | --- | --- |")
	for _, c := range cells {
		line("%s", c)
	}
}

func coreSpread(d Distribution) string {
	if d.Count == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.4f / %.4f / %.4f (%d)", d.P50, d.P95, d.Max, d.Count)
}

func mib(d Distribution) string {
	if d.Count == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.1f / %.1f / %.1f (%d)", d.P50/(1<<20), d.P95/(1<<20), d.Max/(1<<20), d.Count)
}
