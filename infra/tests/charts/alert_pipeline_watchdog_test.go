// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

// When the store, its Alertmanager or their host stops, no alert says so: the pipeline
// that would deliver it is the thing that stopped. So the store evaluates an alert that
// always fires, and Alertmanager sends it every minute to a dead man's switch outside the
// platform, which notifies when the pings stop (F1.11).
func TestWatchdogAlwaysFiresAndReachesTheDeadMansSwitchEveryMinute(t *testing.T) {
	_, groups := metricsStoreRules(t)
	var expr string
	for _, g := range groups {
		for _, r := range g.Rules {
			if r.Alert == "Watchdog" {
				expr = "found"
			}
		}
	}
	if expr == "" {
		t.Fatal("the metrics store evaluates no Watchdog alert")
	}
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "helm", "monitoring", "manifests", "prometheusrule-watchdog.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var rule struct {
		Spec struct {
			Groups []struct {
				Rules []struct {
					Alert string            `yaml:"alert"`
					Expr  string            `yaml:"expr"`
					For   string            `yaml:"for"`
					Label map[string]string `yaml:"labels"`
				} `yaml:"rules"`
			} `yaml:"groups"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(raw, &rule); err != nil {
		t.Fatal(err)
	}
	w := rule.Spec.Groups[0].Rules[0]
	if w.Expr != "vector(1)" || w.For != "" {
		t.Errorf("Watchdog expr = %q for = %q, want vector(1) with no for: it must fire from the first evaluation", w.Expr, w.For)
	}

	c := loadAlertmanagerConfig(t)
	var route map[string]any
	rawAM, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "helm", "monitoring", "alertmanager.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var full map[string]any
	if err := yaml.Unmarshal(rawAM, &full); err != nil {
		t.Fatal(err)
	}
	routes, _ := dig(full, "route", "routes").([]any)
	if len(routes) == 0 || dig(routes[0], "matchers", 0) != `alertname="Watchdog"` {
		t.Fatalf("the first route does not match Watchdog: %v", routes)
	}
	route, _ = routes[0].(map[string]any)
	if route["receiver"] != "deadmans-switch" || route["repeat_interval"] != "1m" || route["group_interval"] != "1m" {
		t.Errorf("Watchdog route = %v, want receiver deadmans-switch repeated every minute", route)
	}
	for _, r := range c.Receivers {
		if r.Name != "deadmans-switch" {
			continue
		}
		if len(r.WebhookConfigs) != 1 || r.WebhookConfigs[0].URLFile != "/etc/alertmanager/secrets/deadmans-switch-url" || r.WebhookConfigs[0].URL != "" {
			t.Errorf("deadmans-switch receiver = %+v, want one webhook reading its address from the secret file", r)
		}
		return
	}
	t.Error("alertmanager.yml has no deadmans-switch receiver")
}
