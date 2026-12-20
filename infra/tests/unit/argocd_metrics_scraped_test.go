// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

// The capacity run measures the deploy path from the metrics store: the application
// controller's queues and the repo server's git latency (platformcapacity.DeployPath). The
// store scrapes a Service by its prometheus.io annotations (the kubernetes-service-endpoints
// job), and the ServiceMonitors the chart also makes are read by nothing, so a component
// without the annotations has no series and its measure reads "no series" (#969).
func TestTheArgoCDMetricsTheCapacityRunReadsAreScraped(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "infra/helm/argocd/values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]struct {
		Metrics struct {
			Enabled bool `yaml:"enabled"`
			Service struct {
				Annotations map[string]string `yaml:"annotations"`
			} `yaml:"service"`
		} `yaml:"metrics"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	for component, port := range map[string]string{"controller": "8082", "repoServer": "8084"} {
		m := values[component].Metrics
		if !m.Enabled || m.Service.Annotations["prometheus.io/scrape"] != "true" || m.Service.Annotations["prometheus.io/port"] != port {
			t.Errorf("%s: metrics enabled %v, annotations %v; want scrape \"true\" on port %s", component, m.Enabled, m.Service.Annotations, port)
		}
	}
}
