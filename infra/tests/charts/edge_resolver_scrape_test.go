// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func edgeResolverJob(t *testing.T, env string, extraEnv ...string) map[string]any {
	t.Helper()
	for _, j := range coreScrapeJobs(t, env, extraEnv...) {
		if j["job_name"] == "edge-resolver" {
			return j
		}
	}
	return nil
}

// The staging edge resolver runs on the host, outside the clusters (#1632), and its index
// age is what the loop-runtime.edge-resolver alerts read. Core's agent scrapes it at the
// host's address on the VPC's network, which the nodes reach (ufw allows the VPC supernet),
// on the metrics port the edge task gives it.
func TestStagingCorePrometheusScrapesTheHostsEdgeResolver(t *testing.T) {
	job := edgeResolverJob(t, "staging", stagingOutputs...)
	if job == nil {
		t.Fatal("the staging core Prometheus has no edge-resolver job")
	}
	task, err := os.ReadFile(filepath.Join(repoRoot(t), "taskfiles/staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	port := regexp.MustCompile(`(?m)^\s*EDGE_RESOLVER_METRICS_PORT: ([0-9]+)$`).FindSubmatch(task)
	if port == nil {
		t.Fatal("taskfiles/staging.yml sets no EDGE_RESOLVER_METRICS_PORT")
	}
	if got, want := staticTargets(job), []string{"10.40.0.1:" + string(port[1])}; len(got) != 1 || got[0] != want[0] {
		t.Errorf("targets = %v, want %v: the host on the VPC network, at the resolver's metrics port", got, want)
	}
	if !regexp.MustCompile(`EDGE_RESOLVER_METRICS_LISTEN=0\.0\.0\.0:\{\{\.EDGE_RESOLVER_METRICS_PORT\}\}`).Match(task) {
		t.Error("the edge task does not have the resolver serve its metrics where the VPC's nodes reach it")
	}
}

func TestDevCorePrometheusDoesNotScrapeAnEdgeResolver(t *testing.T) {
	if job := edgeResolverJob(t, "dev"); job != nil {
		t.Errorf("dev scrapes an edge resolver it does not run: %v", job)
	}
}
