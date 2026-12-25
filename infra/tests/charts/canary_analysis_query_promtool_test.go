// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The canary analysis query, as the renderer emits it (the canary-manual fixture
// of api/internal/manifests/testdata/cell-delivery, checked against the renderer
// there), evaluated by promtool over Traefik series. A canary that answers only
// with errors scores 0: Prometheus drops a division with an empty side, so an
// absent successful-response series must count as zero. With no request series
// at all the result stays empty, which the analysis treats as no evidence.
func TestCanaryAnalysisQueryScoresErrorsAsZero(t *testing.T) {
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		t.Fatal("promtool is not on PATH: the canary analysis query is evaluated by it (CI installs it; https://prometheus.io/download)")
	}
	fixture, err := os.ReadFile(filepath.Join(repoRoot(t), "api", "internal", "manifests", "testdata", "cell-delivery", "canary-manual.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var query string
	dec := yaml.NewDecoder(bytes.NewReader(fixture))
	for {
		var doc struct {
			Kind string `yaml:"kind"`
			Spec struct {
				Metrics []struct {
					Provider struct {
						Prometheus struct {
							Query string `yaml:"query"`
						} `yaml:"prometheus"`
					} `yaml:"provider"`
				} `yaml:"metrics"`
			} `yaml:"spec"`
		}
		if err := dec.Decode(&doc); err != nil {
			break
		}
		if doc.Kind == "AnalysisTemplate" && len(doc.Spec.Metrics) == 1 {
			query = doc.Spec.Metrics[0].Provider.Prometheus.Query
		}
	}
	if query == "" {
		t.Fatal("the canary-manual fixture holds no AnalysisTemplate with one metric")
	}
	const service = "loop-runtime-tenant-a-shop-canary-manual-ebdzcgqyls4s-shop-api-canary-8080@kubernetescrd"
	if !strings.Contains(query, `service="`+service+`"`) {
		t.Fatalf("the query does not select %s: %s", service, query)
	}
	series := func(svc, code, values string) string {
		return fmt.Sprintf("      - series: 'traefik_service_requests_total{service=%q,code=%q}'\n        values: '%s'\n", svc, code, values)
	}
	exprTest := func(exp string) string {
		return fmt.Sprintf("    promql_expr_test:\n      - expr: %q\n        eval_time: 5m\n        exp_samples:%s\n", query, exp)
	}
	sample := func(v string) string { return "\n          - labels: '{}'\n            value: " + v }
	cases := "rule_files: [rules.yml]\nevaluation_interval: 1m\ntests:\n" +
		// Only 5xx responses, one a second: the canary fails everything it serves.
		"  - interval: 1m\n    input_series:\n" + series(service, "503", "0+60x10") + exprTest(sample("0")) +
		// Nine good responses for each error.
		"  - interval: 1m\n    input_series:\n" + series(service, "200", "0+540x10") + series(service, "500", "0+60x10") + exprTest(sample("0.9")) +
		// Only another app's canary has requests: nothing measured for this one.
		"  - interval: 1m\n    input_series:\n" + series(strings.Replace(service, "shop-api-canary", "shop-api-canary-extra-canary", 1), "200", "0+60x10") + exprTest(" []")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rules.yml"), []byte("groups: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cases.yml"), []byte(cases), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(promtool, "test", "rules", "cases.yml")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("promtool test rules: %v\n%s\ncases:\n%s", err, out, cases)
	}
}
