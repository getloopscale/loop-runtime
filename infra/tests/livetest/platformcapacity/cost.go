// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"slices"
	"sync"
	"time"
)

// HourlyRate is what the clusters of a sample cost an hour, in US$: every node at its
// instance type's on-demand price (defaultNode for a type with none, named in unknown) and
// every cluster's control plane. Spot nodes are priced on demand, so the estimate is an
// upper bound; load balancers, NAT, storage and traffic are not in it.
func HourlyRate(s Sample, prices map[string]float64, defaultNode, controlPlane float64) (rate float64, unknown []string) {
	for _, c := range s.Clusters {
		rate += controlPlane
		for instanceType, n := range c.InstanceTypes {
			price, ok := prices[instanceType]
			if !ok {
				price = defaultNode
				if !slices.Contains(unknown, instanceType) {
					unknown = append(unknown, instanceType)
				}
			}
			rate += price * float64(n)
		}
	}
	slices.Sort(unknown)
	return rate, unknown
}

// CostMeter accrues the cost of the clusters over a run: the rate of each sample holds
// until the next one.
type CostMeter struct {
	mu                        sync.Mutex
	prices                    map[string]float64
	defaultNode, controlPlane float64
	spent, rate               float64
	last                      time.Time
	unknown                   []string
}

// NewCostMeter returns a meter with nothing spent.
func NewCostMeter(prices map[string]float64, defaultNode, controlPlane float64) *CostMeter {
	return &CostMeter{prices: prices, defaultNode: defaultNode, controlPlane: controlPlane}
}

// Observe adds the time since the last sample at its rate, and takes the rate of s.
func (m *CostMeter) Observe(s Sample) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.last.IsZero() && s.At.After(m.last) {
		m.spent += m.rate * s.At.Sub(m.last).Hours()
	}
	if s.At.After(m.last) {
		m.last = s.At
	}
	rate, unknown := HourlyRate(s, m.prices, m.defaultNode, m.controlPlane)
	m.rate = rate
	for _, t := range unknown {
		if !slices.Contains(m.unknown, t) {
			m.unknown = append(m.unknown, t)
		}
	}
}

// Spent is the cost up to the last sample.
func (m *CostMeter) Spent() float64 { m.mu.Lock(); defer m.mu.Unlock(); return m.spent }

// Rate is the hourly rate of the last sample.
func (m *CostMeter) Rate() float64 { m.mu.Lock(); defer m.mu.Unlock(); return m.rate }

// Projected is what will have been spent after d more at the last sample's rate.
func (m *CostMeter) Projected(d time.Duration) float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.spent + m.rate*d.Hours()
}

// Unpriced names the instance types priced at the default.
func (m *CostMeter) Unpriced() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Sorted(slices.Values(m.unknown))
}
