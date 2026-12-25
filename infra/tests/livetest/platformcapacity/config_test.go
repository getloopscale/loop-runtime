// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func envOf(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func TestConfigFromEnv_DefaultsAreTheSafeRamp(t *testing.T) {
	cfg, err := ConfigFromEnv(envOf(nil))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.Steps, []int{10, 25, 50, 100, 200}) {
		t.Errorf("steps = %v", cfg.Steps)
	}
	if cfg.Caps.MaxCostUSD != 15 || cfg.Caps.MaxDuration != 120*time.Minute || cfg.Caps.MaxNodes != 60 {
		t.Errorf("caps = %+v", cfg.Caps)
	}
	if cfg.SLOs.MinDeploySuccessRate != 0.95 || cfg.SLOs.MaxTimeToActiveP95 != 15*time.Minute ||
		cfg.SLOs.MaxEdgeP95 != 800*time.Millisecond || cfg.SLOs.MaxEdgeP99 != 2*time.Second || cfg.SLOs.MaxEdgeErrorRate != 0.01 {
		t.Errorf("slos = %+v", cfg.SLOs)
	}
	if cfg.AppsPerTenant != 5 || cfg.TenantConcurrency != 3 || cfg.Plan != "pro" {
		t.Errorf("tenants: %d apps each, %d deploys at once, plan %s", cfg.AppsPerTenant, cfg.TenantConcurrency, cfg.Plan)
	}
	if cfg.Prices["t3.large"] != 0.0832 || cfg.Prices["t3.xlarge"] != 0.1664 {
		t.Errorf("prices = %v", cfg.Prices)
	}
	if cfg.Load.RPSPerApp != 2 || cfg.Load.MaxTotalRPS != 400 || cfg.Load.Duration != 5*time.Minute {
		t.Errorf("load = %+v", cfg.Load)
	}
}

func TestConfigFromEnv_ReadsEveryParameter(t *testing.T) {
	cfg, err := ConfigFromEnv(envOf(map[string]string{
		"LOOP_RUNTIME_CAPACITY_STEPS":           "5, 15",
		"LOOP_RUNTIME_CAPACITY_APPS_PER_TENANT": "3",
		"LOOP_RUNTIME_CAPACITY_MAX_USD":         "12.5",
		"LOOP_RUNTIME_CAPACITY_MAX_MINUTES":     "30",
		"LOOP_RUNTIME_CAPACITY_MAX_NODES":       "20",
		"LOOP_RUNTIME_CAPACITY_SLO_ACTIVE_P95":  "10m",
		"LOOP_RUNTIME_CAPACITY_SLO_EDGE_P95":    "300ms",
		"LOOP_RUNTIME_CAPACITY_SLO_EDGE_ERRORS": "0.005",
		"LOOP_RUNTIME_CAPACITY_RPS_PER_APP":     "1",
		"LOOP_RUNTIME_CAPACITY_LOAD_DURATION":   "90s",
		"LOOP_RUNTIME_CAPACITY_PRICES":          "m7i.large=0.1008, t3.medium=0.0416",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.Steps, []int{5, 15}) || cfg.AppsPerTenant != 3 || cfg.Caps.MaxCostUSD != 12.5 ||
		cfg.Caps.MaxDuration != 30*time.Minute || cfg.Caps.MaxNodes != 20 || cfg.SLOs.MaxTimeToActiveP95 != 10*time.Minute ||
		cfg.SLOs.MaxEdgeP95 != 300*time.Millisecond || cfg.SLOs.MaxEdgeErrorRate != 0.005 || cfg.Load.RPSPerApp != 1 ||
		cfg.Load.Duration != 90*time.Second || cfg.Prices["m7i.large"] != 0.1008 || cfg.Prices["t3.medium"] != 0.0416 {
		t.Errorf("cfg = %+v", cfg)
	}
}

// Every cap has a ceiling a typo cannot lift: the run is a test of the platform, not of the
// account's bill.
func TestConfigFromEnv_RefusesWhatIsUnsafeOrMeaningless(t *testing.T) {
	for name, values := range map[string]map[string]string{
		"steps that go down":           {"LOOP_RUNTIME_CAPACITY_STEPS": "10,5"},
		"a step of zero apps":          {"LOOP_RUNTIME_CAPACITY_STEPS": "0,5"},
		"a step above the ceiling":     {"LOOP_RUNTIME_CAPACITY_STEPS": "10,501"},
		"no steps":                     {"LOOP_RUNTIME_CAPACITY_STEPS": " "},
		"a cost above the ceiling":     {"LOOP_RUNTIME_CAPACITY_MAX_USD": "250"},
		"a cost of zero":               {"LOOP_RUNTIME_CAPACITY_MAX_USD": "0"},
		"a run longer than a machine":  {"LOOP_RUNTIME_CAPACITY_MAX_MINUTES": "141"},
		"a node cap above the ceiling": {"LOOP_RUNTIME_CAPACITY_MAX_NODES": "201"},
		"a load above the ceiling":     {"LOOP_RUNTIME_CAPACITY_MAX_RPS": "5000"},
		"an error rate above one":      {"LOOP_RUNTIME_CAPACITY_SLO_EDGE_ERRORS": "1.5"},
		"a success rate of zero":       {"LOOP_RUNTIME_CAPACITY_SLO_DEPLOY_SUCCESS": "0"},
		"a duration that is no time":   {"LOOP_RUNTIME_CAPACITY_SLO_ACTIVE_P95": "soon"},
		"a price that is no number":    {"LOOP_RUNTIME_CAPACITY_PRICES": "m7i.large=cheap"},
		"apps per tenant of zero":      {"LOOP_RUNTIME_CAPACITY_APPS_PER_TENANT": "0"},
	} {
		if _, err := ConfigFromEnv(envOf(values)); err == nil {
			t.Errorf("%s: accepted", name)
		} else if !strings.Contains(err.Error(), "LOOP_RUNTIME_CAPACITY_") {
			t.Errorf("%s: the error does not name the variable: %v", name, err)
		}
	}
}

// Steps per cell make each step the apps per cell times the cells, and "proof" is the ramp
// of the phase 10 proof.
func TestConfigFromEnv_StepsPerCellMultiplyByTheCells(t *testing.T) {
	sha := "0123456789abcdef0123456789abcdef01234567"
	cfg, err := ConfigFromEnv(envOf(map[string]string{
		"LOOP_RUNTIME_CAPACITY_STEPS_PER_CELL": "5, 10", "LOOP_RUNTIME_CAPACITY_CELLS": "2", "LOOP_RUNTIME_CAPACITY_COMMIT": sha,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.StepsPerCell, []int{5, 10}) || !slices.Equal(cfg.Steps, []int{10, 20}) || cfg.Cells != 2 || cfg.Commit != sha {
		t.Errorf("per cell %v, steps %v, cells %d, commit %q", cfg.StepsPerCell, cfg.Steps, cfg.Cells, cfg.Commit)
	}
	proof, err := ConfigFromEnv(envOf(map[string]string{"LOOP_RUNTIME_CAPACITY_STEPS_PER_CELL": "proof", "LOOP_RUNTIME_CAPACITY_CELLS": "2"}))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(proof.StepsPerCell, []int{50, 80, 110, 140, 160}) || !slices.Equal(proof.Steps, []int{100, 160, 220, 280, 320}) {
		t.Errorf("the proof ramp: per cell %v, steps %v", proof.StepsPerCell, proof.Steps)
	}
	for name, values := range map[string]map[string]string{
		"steps per cell without the cells": {"LOOP_RUNTIME_CAPACITY_STEPS_PER_CELL": "5"},
		"both kinds of steps":              {"LOOP_RUNTIME_CAPACITY_STEPS_PER_CELL": "5", "LOOP_RUNTIME_CAPACITY_CELLS": "2", "LOOP_RUNTIME_CAPACITY_STEPS": "10"},
		"more apps than the ceiling":       {"LOOP_RUNTIME_CAPACITY_STEPS_PER_CELL": "300", "LOOP_RUNTIME_CAPACITY_CELLS": "2"},
		"the proof ramp on too many cells": {"LOOP_RUNTIME_CAPACITY_STEPS_PER_CELL": "proof", "LOOP_RUNTIME_CAPACITY_CELLS": "4"},
		"steps per cell that go down":      {"LOOP_RUNTIME_CAPACITY_STEPS_PER_CELL": "10,5", "LOOP_RUNTIME_CAPACITY_CELLS": "2"},
		"cells above the ceiling":          {"LOOP_RUNTIME_CAPACITY_STEPS_PER_CELL": "5", "LOOP_RUNTIME_CAPACITY_CELLS": "11"},
		"a commit that is no SHA":          {"LOOP_RUNTIME_CAPACITY_COMMIT": "develop"},
		"a commit that is a short SHA":     {"LOOP_RUNTIME_CAPACITY_COMMIT": "0123456"},
	} {
		if _, err := ConfigFromEnv(envOf(values)); err == nil {
			t.Errorf("%s: accepted", name)
		} else if !strings.Contains(err.Error(), "LOOP_RUNTIME_CAPACITY_") {
			t.Errorf("%s: the error does not name the variable: %v", name, err)
		}
	}
}
