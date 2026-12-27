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

// Each loop-edge pod runs a resolver whose index age the loop-runtime.edge-resolver
// alerts read. Core's Prometheus finds the fleet's pods and scrapes each one on the
// resolver's metrics port, labelled with its pod, wherever the fleet runs.
func TestCorePrometheusScrapesTheResolverOfEveryEdgePod(t *testing.T) {
	for env, outputs := range map[string][]string{"staging": stagingOutputs, "preprod": preprodOutputs} {
		t.Run(env, func(t *testing.T) {
			var job map[string]any
			for _, j := range coreScrapeJobs(t, env, outputs...) {
				if j["job_name"] == "loop-edge-resolver" {
					job = j
				}
			}
			if job == nil {
				t.Fatal("the core Prometheus has no loop-edge-resolver job")
			}
			sd, _ := job["kubernetes_sd_configs"].([]any)
			if len(sd) != 1 || dig(sd[0], "role") != "pod" {
				t.Fatalf("kubernetes_sd_configs = %v, want the pods", sd)
			}
			if names, _ := dig(sd[0], "namespaces", "names").([]any); len(names) != 1 || names[0] != "loop-runtime-system" {
				t.Errorf("namespaces = %v, want loop-runtime-system", names)
			}
			keeps := map[string]string{}
			relabels, _ := job["relabel_configs"].([]any)
			for _, r := range relabels {
				rm, _ := r.(map[string]any)
				labels, _ := rm["source_labels"].([]any)
				if rm["action"] == "keep" && len(labels) == 1 {
					keeps[labels[0].(string)] = rm["regex"].(string)
				}
				if rm["target_label"] == "pod" && (len(labels) != 1 || labels[0] != "__meta_kubernetes_pod_name") {
					t.Errorf("the pod label comes from %v", labels)
				}
			}
			if keeps["__meta_kubernetes_pod_label_app_kubernetes_io_name"] != "loop-edge" {
				t.Errorf("the job keeps pods by %v, want app.kubernetes.io/name=loop-edge", keeps)
			}
			if keeps["__meta_kubernetes_pod_container_port_name"] != "resolver-metrics" {
				t.Errorf("the job keeps ports by %v, want the chart's resolver-metrics port", keeps)
			}
		})
	}
}
