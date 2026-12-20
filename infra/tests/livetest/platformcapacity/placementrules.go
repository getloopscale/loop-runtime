// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"context"
	"errors"
)

// placementRulesQuery is the API's count of placement decisions, by the rule that chose the
// cell (api/internal/placement): usage, tenant_count or tenant_count_fallback.
const placementRulesQuery = "sum by (rule) (loop_runtime_placement_decisions_total)"

// PlacementRuleSampler reads the platform's placement decisions so far, by rule. A Sampler
// may be one; the run then keeps the decisions each step made.
type PlacementRuleSampler interface {
	PlacementRules(ctx context.Context) (map[string]float64, error)
}

// PlacementRules reads the API's placement decisions so far from the metrics store.
func (s ClusterSampler) PlacementRules(ctx context.Context) (map[string]float64, error) {
	if s.Metrics == nil {
		return nil, errors.New("no metrics store: the placement decisions are the API's counter there")
	}
	samples, err := s.Metrics.vector(ctx, placementRulesQuery)
	if err != nil {
		return nil, err
	}
	out := map[string]float64{}
	for _, sm := range samples {
		if rule := sm.Metric["rule"]; rule != "" {
			out[rule] += sm.Value
		}
	}
	return out, nil
}

// placementRuleDelta is what the counters added from before to after, or nil when any of
// them went down: an API replica restarted, and the difference says nothing about the step.
func placementRuleDelta(before, after map[string]float64) map[string]float64 {
	for rule, was := range before {
		if after[rule] < was {
			return nil
		}
	}
	delta := map[string]float64{}
	for rule, now := range after {
		delta[rule] = now - before[rule]
	}
	return delta
}
