// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The nightly rebuild takes every component of staging down, and the critical alerts fire
// when a component is gone (#552). They wait until the rebuild is over.

const stagingOnlyRules = "infra/staging/metrics-store/rules"

func TestStagingRebuildAlertFiresOnlyDuringTheRebuild(t *testing.T) {
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("promtool is not on PATH, and CI must test the alerts")
		}
		t.Skip("promtool is not on PATH")
	}
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "rules"), os.DirFS(filepath.Join(repoRoot(t), stagingOnlyRules))); err != nil {
		t.Fatal(err)
	}
	cases, err := os.ReadFile("testdata/staging_rebuild_alert.yaml")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "cases.yaml")
	if err := os.WriteFile(file, cases, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(promtool, "test", "rules", file).CombinedOutput(); err != nil {
		t.Errorf("promtool test rules: %v\n%s", err, out)
	}
}

func TestAlertmanagerHoldsAlertsBackDuringTheStagingRebuild(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "helm", "monitoring", "alertmanager.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		InhibitRules []struct {
			Source []string `yaml:"source_matchers"`
			Target []string `yaml:"target_matchers"`
			Equal  []string `yaml:"equal"`
		} `yaml:"inhibit_rules"`
	}
	if err := yaml.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	for _, r := range config.InhibitRules {
		if !slices.Equal(r.Source, []string{`alertname="StagingRebuild"`}) {
			continue
		}
		// The watchdog has severity none: holding it back would report the pipeline as dead.
		if !slices.Equal(r.Target, []string{`severity=~"warning|critical|page"`}) {
			t.Errorf("target = %v", r.Target)
		}
		if len(r.Equal) != 0 {
			t.Errorf("equal = %v: StagingRebuild has no label in common with the alerts it holds back", r.Equal)
		}
		return
	}
	t.Error("no inhibit rule has StagingRebuild as its source")
}

// Only staging is rebuilt every night. The rendered rules are what every environment loads.
func TestOtherEnvironmentsDoNotLoadTheStagingRebuildAlert(t *testing.T) {
	dir := t.TempDir()
	renderStoreRules(t, dir)
	files, err := filepath.Glob(filepath.Join(dir, "rules", "*.yml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no rendered rules (%v)", err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "StagingRebuild") {
			t.Errorf("%s defines StagingRebuild", filepath.Base(f))
		}
	}
}
