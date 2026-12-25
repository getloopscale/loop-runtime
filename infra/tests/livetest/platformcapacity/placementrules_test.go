// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// ruleSampler answers the cumulative placement decisions by rule, one reading per call: the
// baseline first, then one after each step.
type ruleSampler struct {
	*fakeSampler
	readings []map[string]float64
	calls    int
}

func (r *ruleSampler) PlacementRules(context.Context) (map[string]float64, error) {
	i := min(r.calls, len(r.readings)-1)
	r.calls++
	return r.readings[i], nil
}

// Each step keeps the placement decisions it made, by rule, so a run proves which rule
// placed its tenants: the load rule, not the tenant count it falls back to (#980).
func TestRun_KeepsTheDecisionsEachStepMadeByRule(t *testing.T) {
	h := newHarness(t)
	sampler := &ruleSampler{fakeSampler: h.sampler, readings: []map[string]float64{
		{"usage": 3, "tenant_count_fallback": 1},
		{"usage": 4, "tenant_count_fallback": 1},
		{"usage": 5, "tenant_count_fallback": 2},
		{"usage": 7, "tenant_count_fallback": 2, "tenant_count": 1},
	}}

	report := Run(context.Background(), h.cfg, Deps{Tenants: h.tenants, Deployer: h.deployer, Sampler: sampler, Load: h.load,
		Clock: h.clock.Now, LedgerPath: h.ledger, Log: func(string, ...any) {}})

	if len(report.Steps) != 3 {
		t.Fatalf("steps = %d, want 3 (%s)", len(report.Steps), report.StopReason)
	}
	want := []map[string]float64{
		{"usage": 1, "tenant_count_fallback": 0},
		{"usage": 1, "tenant_count_fallback": 1},
		{"usage": 2, "tenant_count_fallback": 0, "tenant_count": 1},
	}
	for i, step := range report.Steps {
		if !equalRules(step.PlacementRules, want[i]) {
			t.Errorf("step %d placement_rules = %v, want %v", i+1, step.PlacementRules, want[i])
		}
	}
}

// A counter that went down means an API replica restarted in the step: the difference says
// nothing about the step, so the step keeps none rather than a wrong count.
func TestRun_KeepsNoDecisionsForAStepWhoseCounterWasReset(t *testing.T) {
	h := newHarness(t)
	sampler := &ruleSampler{fakeSampler: h.sampler, readings: []map[string]float64{
		{"usage": 3}, {"usage": 1}, {"usage": 4}, {"usage": 6},
	}}

	report := Run(context.Background(), h.cfg, Deps{Tenants: h.tenants, Deployer: h.deployer, Sampler: sampler, Load: h.load,
		Clock: h.clock.Now, LedgerPath: h.ledger, Log: func(string, ...any) {}})

	if got := report.Steps[0].PlacementRules; got != nil {
		t.Errorf("step 1 placement_rules = %v after a reset, want none", got)
	}
	if got := report.Steps[1].PlacementRules; !equalRules(got, map[string]float64{"usage": 3}) {
		t.Errorf("step 2 placement_rules = %v, want usage 3", got)
	}
}

func equalRules(got, want map[string]float64) bool {
	if len(got) != len(want) {
		return false
	}
	for rule, n := range want {
		if v, ok := got[rule]; !ok || v != n {
			return false
		}
	}
	return true
}

// The live sampler reads the decisions from the API's counter in the metrics store.
func TestClusterSamplerReadsThePlacementDecisionsByRuleFromTheStore(t *testing.T) {
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.FormValue("query")
		result := []map[string]any{
			{"metric": map[string]string{"rule": "usage"}, "value": []any{1.0, "7"}},
			{"metric": map[string]string{"rule": "tenant_count_fallback"}, "value": []any{1.0, "0"}},
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": result}})
	}))
	defer srv.Close()
	sampler := ClusterSampler{Metrics: &MetricsStore{URL: srv.URL, Client: srv.Client(), ClusterLabel: "cluster"}}

	got, err := sampler.PlacementRules(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !equalRules(got, map[string]float64{"usage": 7, "tenant_count_fallback": 0}) {
		t.Errorf("rules = %v", got)
	}
	if query != "sum by (rule) (loop_runtime_placement_decisions_total)" {
		t.Errorf("query = %q", query)
	}
}
