// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Every critical alert has a promtool case that makes it fire (#526). A rule that can
// no longer fire, because its metric was renamed, its threshold moved or its vector
// matching drops every series, fails here instead of going quiet in production.
// Each alert also has a case on healthy series where it must stay silent, so a rule
// that pages on a working platform fails here too.
// The cases live in testdata/critical_alerts, one file per rule file render_rules.py
// writes, and each case states the labels and annotations the alert must carry.

const criticalAlertCases = "testdata/critical_alerts"

type promtoolCases struct {
	RuleFiles []string `yaml:"rule_files"`
	Tests     []struct {
		AlertRuleTest []struct {
			Alertname string           `yaml:"alertname"`
			ExpAlerts []map[string]any `yaml:"exp_alerts"`
		} `yaml:"alert_rule_test"`
	} `yaml:"tests"`
}

// renderStoreRules writes the store's rule files into <dir>/rules.
func renderStoreRules(t *testing.T, dir string) {
	t.Helper()
	if err := exec.Command("python3", "-c", "import yaml").Run(); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("python3 with PyYAML is not available, and CI must render the store's rules")
		}
		t.Skip("python3 with PyYAML is not available")
	}
	render := exec.Command("python3", "-I", filepath.Join(repoRoot(t), "infra", "staging", "metrics-store", "render_rules.py"), filepath.Join(dir, "rules"))
	if b, err := render.CombinedOutput(); err != nil {
		t.Fatalf("render_rules.py: %v\n%s", err, b)
	}
}

// criticalAlertsIn returns the alerts with severity critical or page in the rendered rule
// files, by name.
func criticalAlertsIn(t *testing.T, rulesDir string) map[string]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(rulesDir, "*.yml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no rendered rule files in %s (%v)", rulesDir, err)
	}
	critical := map[string]string{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Groups []struct {
				Rules []struct {
					Alert  string            `yaml:"alert"`
					Labels map[string]string `yaml:"labels"`
				} `yaml:"rules"`
			} `yaml:"groups"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("decode %s: %v", f, err)
		}
		for _, g := range doc.Groups {
			for _, r := range g.Rules {
				if r.Alert != "" && (r.Labels["severity"] == "critical" || r.Labels["severity"] == "page") {
					critical[r.Alert] = filepath.Base(f)
				}
			}
		}
	}
	return critical
}

func TestCriticalAlertsFireUnderPromtool(t *testing.T) {
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		// CI installs promtool; there a skip would hide every critical rule from the gate.
		if os.Getenv("CI") != "" {
			t.Fatal("promtool is not on PATH, and CI must test the critical alerts")
		}
		t.Skip("promtool is not on PATH (https://prometheus.io/download)")
	}
	work := t.TempDir()
	renderStoreRules(t, work)
	critical := criticalAlertsIn(t, filepath.Join(work, "rules"))
	if len(critical) == 0 {
		t.Fatal("the rendered rules hold no critical alert: the gate covers nothing")
	}

	caseFiles, err := filepath.Glob(filepath.Join(criticalAlertCases, "*.yaml"))
	if err != nil || len(caseFiles) == 0 {
		t.Fatalf("no promtool cases in %s (%v)", criticalAlertCases, err)
	}
	fired, silent := map[string]bool{}, map[string]bool{}
	for _, f := range caseFiles {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var cases promtoolCases
		if err := yaml.Unmarshal(raw, &cases); err != nil {
			t.Fatalf("decode %s: %v", f, err)
		}
		for _, rf := range cases.RuleFiles {
			if _, err := os.Stat(filepath.Join(work, rf)); err != nil {
				t.Errorf("%s loads %s, which render_rules.py does not write", filepath.Base(f), rf)
			}
		}
		for _, tc := range cases.Tests {
			for _, a := range tc.AlertRuleTest {
				if len(a.ExpAlerts) > 0 {
					fired[a.Alertname] = true
				} else {
					silent[a.Alertname] = true
				}
			}
		}
		if err := os.WriteFile(filepath.Join(work, filepath.Base(f)), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []struct {
		covered map[string]bool
		outcome string
	}{
		{fired, "makes them fire"},
		{silent, "keeps them silent on healthy series"},
	} {
		var untested []string
		for name, file := range critical {
			if !want.covered[name] {
				untested = append(untested, name+" ("+file+")")
			}
		}
		sort.Strings(untested)
		if len(untested) > 0 {
			t.Errorf("%d critical alerts have no promtool case that %s; add one to %s:\n  %s",
				len(untested), want.outcome, criticalAlertCases, strings.Join(untested, "\n  "))
		}
	}

	for _, f := range caseFiles {
		name := filepath.Base(f)
		t.Run(strings.TrimSuffix(name, ".yaml"), func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command(promtool, "test", "rules", name)
			cmd.Dir = work
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("promtool test rules %s: %v\n%s", name, err, out)
			}
		})
	}
}
