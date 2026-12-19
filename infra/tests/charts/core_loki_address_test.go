// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

// Loki runs on the build cluster, and core has no loki Service. Grafana and loop-runtime-api
// on core read it at the address of the environment's topology: the loki-internal ALB where
// the AWS Load Balancer Controller publishes it, the build serverlb's port in the k3d
// cross-cluster topologies, and the Loki the environment's Promtail pushes to elsewhere.
// Both releases read the same address (#938).
func TestCoreReadsLokiAtTheBuildClustersAddress(t *testing.T) {
	for env, want := range map[string]string{
		"staging":           "https://172.29.0.1:9597/_aws/elasticloadbalancing/loki.example",
		"preprod":           "http://internal-loki-test.us-east-1.elb.amazonaws.com",
		"standalone-public": "http://host.k3d.internal:30120",
		"dev":               "http://172.18.0.3:30094",
		"drill":             "http://loki-internal.drill.drill.getloopscale.com:3100",
		"prod":              "http://loki.loop-runtime-platform.internal:3100",
	} {
		t.Run(env, func(t *testing.T) {
			t.Parallel()
			grafana, api := coreLokiAddresses(t, env, nil)
			if grafana != want {
				t.Errorf("Grafana's Loki datasource = %q, want %q", grafana, want)
			}
			if api != want {
				t.Errorf("loop-runtime-api config.lokiUrl = %q, want %q", api, want)
			}
		})
	}
}

// Before the build sync of an AWS environment the ALB has no name yet: Grafana gets no Loki
// datasource rather than one that names a Service core lacks, and the second core sync
// (infra/preprod/sync.sh middlewares, task staging:platform) adds it.
func TestCoreLeavesLokiOutUntilTheBuildSyncNamesIt(t *testing.T) {
	for _, env := range []string{"staging", "preprod"} {
		t.Run(env, func(t *testing.T) {
			t.Parallel()
			grafana, api := coreLokiAddresses(t, env, []string{"LOOP_RUNTIME_LOKI_ALB_DNS_NAME="})
			if grafana != "" || api != "" {
				t.Errorf("without the Loki ALB: Grafana's datasource = %q, lokiUrl = %q; want neither rendered", grafana, api)
			}
		})
	}
}

// coreLokiAddresses renders the values helmfile hands core's grafana and loop-runtime-api
// and returns the Loki URL each is given ("" when none).
func coreLokiAddresses(t *testing.T, env string, extraEnv []string) (grafana, api string) {
	t.Helper()
	outputs := append(append(append([]string{}, helmfileBuildEnv...), uniqueEnvOutputs(env)...), drillDatabaseEnv...)
	outputs = append(outputs, extraEnv...)
	dir := t.TempDir()
	helmfileRun(t, outputs, "-f", "infra/helmfile/core.helmfile.yaml.gotmpl", "-e", env,
		"--selector", "name=grafana", "--selector", "name=loop-runtime-api",
		"--output-file-template", filepath.Join(dir, "{{ .Release.Name }}.yaml"), "write-values")

	var grafanaValues struct {
		Datasources map[string]struct {
			Datasources []struct {
				Type string `yaml:"type"`
				URL  string `yaml:"url"`
			} `yaml:"datasources"`
		} `yaml:"datasources"`
	}
	readValues(t, filepath.Join(dir, "grafana.yaml"), &grafanaValues)
	for _, file := range grafanaValues.Datasources {
		for _, ds := range file.Datasources {
			if ds.Type == "loki" {
				if grafana != "" {
					t.Fatalf("Grafana has two Loki datasources: %q and %q", grafana, ds.URL)
				}
				grafana = ds.URL
			}
		}
	}

	var apiValues struct {
		Config struct {
			LokiURL string `yaml:"lokiUrl"`
		} `yaml:"config"`
	}
	readValues(t, filepath.Join(dir, "loop-runtime-api.yaml"), &apiValues)
	return grafana, apiValues.Config.LokiURL
}

func readValues(t *testing.T, path string, into any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("helmfile wrote no values: %v", err)
	}
	if err := yaml.Unmarshal(raw, into); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
}
