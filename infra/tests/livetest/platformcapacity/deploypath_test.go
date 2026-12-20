// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A step that broke at 25 apps on "sync unknown" had no number for Argo CD or its repo
// server, so the issue could not name what was slow (#969). Each step now keeps the deploy
// path's queues and latencies over the step, from the metrics store.
func TestTheDeployPathIsMeasuredOverTheStep(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.FormValue("query")
		queries = append(queries, q)
		var result []map[string]any
		switch {
		case strings.Contains(q, `app_reconciliation_queue`):
			result = []map[string]any{{"metric": map[string]string{}, "value": []any{1.0, "37"}}}
		case strings.Contains(q, `argocd_git_request_duration_seconds_bucket`):
			result = []map[string]any{{"metric": map[string]string{}, "value": []any{1.0, "4.5"}}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": result}})
	}))
	defer srv.Close()
	sampler := ClusterSampler{Metrics: &MetricsStore{URL: srv.URL, Client: srv.Client(), ClusterLabel: "cluster"}}

	got := sampler.DeployPath(context.Background(), 12*time.Minute)
	byName := map[string]DeployPathMeasure{}
	for _, m := range got {
		byName[m.Name] = m
	}
	if m := byName["Argo CD reconciliation queue, max"]; m.Value == nil || *m.Value != 37 {
		t.Errorf("reconciliation queue = %+v", m)
	}
	if m := byName["repo server git request p95, seconds"]; m.Value == nil || *m.Value != 4.5 {
		t.Errorf("git request p95 = %+v", m)
	}
	// A series the store does not have is said to be unmeasured, not zero.
	if m := byName["Argo CD operation queue, max"]; m.Value != nil || m.Note == "" {
		t.Errorf("an absent series reads %+v, want no value and a note", m)
	}
	for _, q := range queries {
		if !strings.Contains(q, "[720s") {
			t.Errorf("query %q does not cover the 12 minutes of the step", q)
		}
	}
	if len(got) < 5 {
		t.Errorf("%d measures, want the queues, reconcile, repo server and failed syncs", len(got))
	}
}

func TestARunKeepsTheDeployPathOfEveryStepAndPrintsIt(t *testing.T) {
	h := newHarness(t)
	h.sampler.path = []DeployPathMeasure{{Name: "Argo CD reconciliation queue, max", Value: ptr(41.0)}}
	report := h.run(context.Background())
	for _, s := range report.Steps {
		if len(s.DeployPath) != 1 || *s.DeployPath[0].Value != 41 {
			t.Errorf("step %d kept %+v", s.Apps, s.DeployPath)
		}
	}
	if !strings.Contains(RenderSummary(report), "| 9 | Argo CD reconciliation queue, max | 41 |") {
		t.Errorf("the summary does not print the deploy path:\n%s", RenderSummary(report))
	}
}

