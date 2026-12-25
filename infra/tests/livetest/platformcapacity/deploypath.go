// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"context"
	"fmt"
	"time"
)

// DeployPathMeasure is one number of the deploy path over a step: Argo CD's queues and
// latencies, the repo server's, and the syncs that failed. A deploy waits on all of them
// after its build, and a step whose releases time out on "sync unknown" is explained by
// them (#969). Value is nil when the store had no series for the query; Note says why.
type DeployPathMeasure struct {
	Name  string   `json:"name"`
	Query string   `json:"query"`
	Value *float64 `json:"value"`
	Note  string   `json:"note,omitempty"`
}

// DeployPathSampler measures the deploy path over the last window. A Sampler may be one;
// the run keeps what it measures with each step.
type DeployPathSampler interface {
	DeployPath(ctx context.Context, window time.Duration) []DeployPathMeasure
}

// deployPathQueries are the measures, each a PromQL template that takes the window as a
// range ("720s"). The names of the series are Argo CD's (controller and repo server metrics).
var deployPathQueries = []struct{ name, query string }{
	{"Argo CD reconciliation queue, max", `max_over_time(sum(workqueue_depth{name="app_reconciliation_queue"})[%s:15s])`},
	{"Argo CD operation queue, max", `max_over_time(sum(workqueue_depth{name="app_operation_processing_queue"})[%s:15s])`},
	{"Argo CD reconcile p95, seconds", `histogram_quantile(0.95, sum by (le) (increase(argocd_app_reconcile_bucket[%s])))`},
	{"repo server git request p95, seconds", `histogram_quantile(0.95, sum by (le) (increase(argocd_git_request_duration_seconds_bucket[%s])))`},
	{"repo server pending requests, max", `max_over_time(sum(argocd_repo_pending_request_total)[%s:15s])`},
	{"Argo CD syncs failed", `sum(increase(argocd_app_sync_total{phase=~"Error|Failed"}[%s]))`},
}

// DeployPath reads the measures from the metrics store over window, at least a minute.
// Without a store it measures nothing.
func (s ClusterSampler) DeployPath(ctx context.Context, window time.Duration) []DeployPathMeasure {
	if s.Metrics == nil {
		return nil
	}
	span := fmt.Sprintf("%ds", int(max(window, time.Minute).Seconds()))
	out := make([]DeployPathMeasure, 0, len(deployPathQueries))
	for _, q := range deployPathQueries {
		m := DeployPathMeasure{Name: q.name, Query: fmt.Sprintf(q.query, span)}
		values, err := s.Metrics.query(ctx, m.Query)
		switch {
		case err != nil:
			m.Note = "the query failed: " + err.Error()
		case len(values) == 0:
			m.Note = "no series in the metrics store"
		default:
			var top float64
			for _, v := range values {
				top = max(top, v)
			}
			m.Value = &top
		}
		out = append(out, m)
	}
	return out
}
