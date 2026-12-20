// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package cellusage samples each cell's compute for load-aware placement
// (getloopscale/loop-runtime#980).
//
// It reads the series the metrics store records per cell from the cell's
// kube-state-metrics (the loop-runtime-cells group of
// infra/helm/monitoring/tenant-app-recording-rules.yml). kube-state-metrics
// already watches every node and pod of the cell and the cell's agent already
// writes its series to the store, so placement adds four instant queries per
// round on the store and no request at all on a cell's API server.
package cellusage

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	promapi "github.com/prometheus/client_golang/api"
	promv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"

	"github.com/getloopscale/loop-runtime/api/internal/placement"
)

// The recorded series, each labelled with the cell's id in `cluster`.
const (
	// AllocatableSeries is what the Ready, schedulable nodes offer, by
	// `resource`: "cpu" in cores, "pods" in slots.
	AllocatableSeries = "loop_runtime_cell_resource:kube_node_status_allocatable:sum"
	// RequestedCPUSeries is the CPU the active pods request, in cores, by
	// `state`: "scheduled" or "pending" (no node yet).
	RequestedCPUSeries = "loop_runtime_cell_state:kube_pod_container_resource_requests_cpu_cores:sum"
	// ScheduledPodsSeries counts the active pods a node took.
	ScheduledPodsSeries = "loop_runtime_cell:kube_pod_scheduled:count"
	// SampleTimeSeries is the time, in seconds, of the cell's latest
	// kube-state-metrics sample.
	SampleTimeSeries = "loop_runtime_cell:kube_state_metrics_sample:timestamp"
)

// Store answers an instant query on the metrics store.
type Store interface {
	Query(ctx context.Context, query string) (model.Vector, error)
}

// PrometheusStore is the metrics store reached through its query API.
type PrometheusStore struct {
	api promv1.API
}

// NewPrometheusStore returns a store querying the Prometheus API at address.
func NewPrometheusStore(address string) (*PrometheusStore, error) {
	client, err := promapi.NewClient(promapi.Config{Address: address})
	if err != nil {
		return nil, fmt.Errorf("prometheus client for %q: %w", address, err)
	}
	return &PrometheusStore{api: promv1.NewAPI(client)}, nil
}

// Query implements Store.
func (p *PrometheusStore) Query(ctx context.Context, query string) (model.Vector, error) {
	value, _, err := p.api.Query(ctx, query, time.Now())
	if err != nil {
		return nil, fmt.Errorf("query %s: %w", query, err)
	}
	vector, ok := value.(model.Vector)
	if !ok {
		return nil, fmt.Errorf("query %s: result is %s, want a vector", query, value.Type())
	}
	return vector, nil
}

// Sampler keeps the latest usage of each cell the store has series for. It
// implements placement.CellUsageSource. A round that fails keeps the previous
// samples, which age until the engine stops trusting them.
type Sampler struct {
	store  Store
	logger *slog.Logger

	mu      sync.RWMutex
	samples map[string]placement.CellUsage
}

var _ placement.CellUsageSource = (*Sampler)(nil)

// NewSampler builds a sampler over the metrics store.
func NewSampler(store Store, logger *slog.Logger) *Sampler {
	return &Sampler{
		store:   store,
		logger:  logger.With("component", "cell-usage-sampler"),
		samples: map[string]placement.CellUsage{},
	}
}

// Run samples every interval until ctx ends, starting at once.
func (s *Sampler) Run(ctx context.Context, interval time.Duration) {
	s.SampleOnce(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.SampleOnce(ctx)
		}
	}
}

// SampleOnce reads every recorded series once and replaces the samples of the
// cells it found. A failed query is logged and changes nothing.
func (s *Sampler) SampleOnce(ctx context.Context) {
	usage, err := s.read(ctx)
	if err != nil {
		s.logger.Warn("cell usage not refreshed; placement keeps the previous samples until they age out", "error", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for cell, u := range usage {
		s.samples[cell] = u
	}
}

// CellUsage returns a copy of the latest samples.
func (s *Sampler) CellUsage(context.Context) (map[string]placement.CellUsage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]placement.CellUsage, len(s.samples))
	for id, u := range s.samples {
		out[id] = u
	}
	return out, nil
}

func (s *Sampler) read(ctx context.Context) (map[string]placement.CellUsage, error) {
	series := map[string]model.Vector{}
	for _, name := range []string{SampleTimeSeries, AllocatableSeries, RequestedCPUSeries, ScheduledPodsSeries} {
		vector, err := s.store.Query(ctx, name)
		if err != nil {
			return nil, err
		}
		series[name] = vector
	}

	usage := map[string]placement.CellUsage{}
	for _, sm := range series[SampleTimeSeries] {
		cell, value, ok := cellValue(sm)
		if !ok {
			continue
		}
		sec, frac := math.Modf(value)
		usage[cell] = placement.CellUsage{SampledAt: time.Unix(int64(sec), int64(frac*1e9))}
	}
	update := func(name string, apply func(u *placement.CellUsage, sm *model.Sample, value float64)) {
		for _, sm := range series[name] {
			cell, value, ok := cellValue(sm)
			if !ok {
				continue
			}
			u, measured := usage[cell]
			if !measured {
				continue // no sample time: the cell stays unmeasured
			}
			apply(&u, sm, value)
			usage[cell] = u
		}
	}
	update(AllocatableSeries, func(u *placement.CellUsage, sm *model.Sample, v float64) {
		switch sm.Metric["resource"] {
		case "cpu":
			u.AllocatableCPUMillis = millis(v)
		case "pods":
			u.AllocatablePods = int64(math.Round(v))
		}
	})
	update(RequestedCPUSeries, func(u *placement.CellUsage, sm *model.Sample, v float64) {
		switch sm.Metric["state"] {
		case "scheduled":
			u.RequestedCPUMillis = millis(v)
		case "pending":
			u.PendingCPUMillis = millis(v)
		}
	})
	update(ScheduledPodsSeries, func(u *placement.CellUsage, _ *model.Sample, v float64) {
		u.ScheduledPods = int64(math.Round(v))
	})
	return usage, nil
}

// cellValue returns the cell and the value of a sample, refusing a sample
// with no cell or a value no count or quantity takes.
func cellValue(sm *model.Sample) (string, float64, bool) {
	cell := string(sm.Metric["cluster"])
	value := float64(sm.Value)
	if cell == "" || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return "", 0, false
	}
	return cell, value, true
}

func millis(cores float64) int64 { return int64(math.Round(cores * 1000)) }
