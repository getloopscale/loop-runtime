// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The API runs 2 to 4 replicas, and each keeps its own counters: a build or a deploy counts
// on the replica that handled it. A static target on the Service address scrapes one replica
// over a kept-alive connection, so the series of the others never reach the metrics store,
// and the alert signal journey found the build and deploy series missing on preprod (#963).
// The job has to find every pod behind the Service and keep which pod each series came from.
func TestTheAPIMetricsAreScrapedFromEveryReplica(t *testing.T) {
	for env, outputs := range map[string][]string{"staging": stagingOutputs, "preprod": preprodOutputs} {
		t.Run(env, func(t *testing.T) {
			var job map[string]any
			for _, j := range coreScrapeJobs(t, env, outputs...) {
				if j["job_name"] == "loop-runtime-api-metrics" {
					job = j
				}
			}
			if job == nil {
				t.Fatal("the core Prometheus has no loop-runtime-api-metrics job")
			}
			if configs, ok := job["static_configs"]; ok {
				t.Errorf("the job scrapes static targets %v: one replica behind the Service answers, the others are never read", configs)
			}
			role := dig(job, "kubernetes_sd_configs", 0, "role")
			if role != "endpoints" && role != "pod" {
				t.Errorf("kubernetes_sd_configs role = %v, want endpoints or pod, one target per replica", role)
			}
			raw, err := yaml.Marshal(job["relabel_configs"])
			if err != nil {
				t.Fatal(err)
			}
			relabel := string(raw)
			for _, want := range []string{"loop-runtime-api;metrics", "action: keep", "__meta_kubernetes_pod_name", "target_label: pod"} {
				if !strings.Contains(relabel, want) {
					t.Errorf("the relabel chain lacks %q, so it does not keep only the API's metrics port of each pod:\n%s", want, relabel)
				}
			}
			if namespaces := fmt.Sprint(dig(job, "kubernetes_sd_configs", 0, "namespaces", "names")); !strings.Contains(namespaces, "loop-runtime-system") {
				t.Errorf("the discovery looks in %s, want loop-runtime-system only", namespaces)
			}
		})
	}
}
