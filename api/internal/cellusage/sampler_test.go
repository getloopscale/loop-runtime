// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellusage

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/common/model"

	"github.com/getloopscale/loop-runtime/api/internal/placement"
)

// store answers each recorded series with a fixed vector, as the metrics store would.
type store struct {
	vectors map[string]model.Vector
	err     error
	queries []string
}

func (s *store) Query(_ context.Context, query string) (model.Vector, error) {
	s.queries = append(s.queries, query)
	if s.err != nil {
		return nil, s.err
	}
	return s.vectors[query], nil
}

func sample(value float64, labels ...string) *model.Sample {
	metric := model.Metric{}
	for i := 0; i+1 < len(labels); i += 2 {
		metric[model.LabelName(labels[i])] = model.LabelValue(labels[i+1])
	}
	return &model.Sample{Metric: metric, Value: model.SampleValue(value)}
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func twoCells(sampledAt time.Time) *store {
	ts := float64(sampledAt.Unix())
	return &store{vectors: map[string]model.Vector{
		AllocatableSeries: {
			sample(3.86, "cluster", "cell-0", "resource", "cpu"),
			sample(15e9, "cluster", "cell-0", "resource", "memory"),
			sample(58, "cluster", "cell-0", "resource", "pods"),
			sample(7.72, "cluster", "cell-1", "resource", "cpu"),
			sample(30e9, "cluster", "cell-1", "resource", "memory"),
			sample(116, "cluster", "cell-1", "resource", "pods"),
		},
		RequestedSeries: {
			sample(0.75, "cluster", "cell-0", "state", "scheduled", "resource", "cpu"),
			sample(2e9, "cluster", "cell-0", "state", "scheduled", "resource", "memory"),
			sample(1, "cluster", "cell-0", "state", "pending", "resource", "cpu"),
			sample(1e9, "cluster", "cell-0", "state", "pending", "resource", "memory"),
			sample(0.1, "cluster", "cell-1", "state", "scheduled", "resource", "cpu"),
			sample(1e8, "cluster", "cell-1", "state", "scheduled", "resource", "memory"),
		},
		PoolHeadroomSeries: {
			sample(6, "cluster", "cell-0", "resource", "cpu"),
			sample(48e9, "cluster", "cell-0", "resource", "memory"),
		},
		ScheduledPodsSeries: {
			sample(2, "cluster", "cell-0"),
			sample(1, "cluster", "cell-1"),
		},
		SampleTimeSeries: {
			sample(ts, "cluster", "cell-0"),
			sample(ts-60, "cluster", "cell-1"),
		},
	}}
}

// Each cell's usage comes from the series the metrics store records from its
// kube-state-metrics, stamped with the time of that cell's latest sample, not the time
// of the query: a cell whose agent stopped writing ages, and placement stops trusting it.
func TestSampleReadsEachCellFromTheMetricsStore(t *testing.T) {
	at := time.Unix(1_800_000_000, 0)
	s := NewSampler(twoCells(at), quiet)

	s.SampleOnce(context.Background())

	got, err := s.CellUsage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]placement.CellUsage{
		"cell-0": {
			AllocatableCPUMillis: 3860, RequestedCPUMillis: 750, PendingCPUMillis: 1000, PoolCPUHeadroomMillis: 6000,
			AllocatableMemoryBytes: 15e9, RequestedMemoryBytes: 2e9, PendingMemoryBytes: 1e9, PoolMemoryHeadroomBytes: 48e9,
			AllocatablePods: 58, ScheduledPods: 2, SampledAt: at,
		},
		// No NodePool on cell-1: it can reach only the nodes it has.
		"cell-1": {
			AllocatableCPUMillis: 7720, RequestedCPUMillis: 100,
			AllocatableMemoryBytes: 30e9, RequestedMemoryBytes: 1e8,
			AllocatablePods: 116, ScheduledPods: 1, SampledAt: at.Add(-time.Minute),
		},
	}
	if len(got) != len(want) {
		t.Fatalf("usage = %+v, want %+v", got, want)
	}
	for cell, w := range want {
		if got[cell] != w {
			t.Errorf("%s usage = %+v\nwant          %+v", cell, got[cell], w)
		}
	}
}

// A cell the store has no sample time for gets no usage: the engine treats it as
// unmeasured and falls back to the tenant count.
func TestSampleSkipsACellWithoutASampleTime(t *testing.T) {
	st := twoCells(time.Unix(1_800_000_000, 0))
	st.vectors[SampleTimeSeries] = model.Vector{sample(1_800_000_000, "cluster", "cell-0")}
	s := NewSampler(st, quiet)

	s.SampleOnce(context.Background())

	got, _ := s.CellUsage(context.Background())
	if _, ok := got["cell-1"]; ok {
		t.Fatalf("cell-1 has usage %+v without a sample time", got["cell-1"])
	}
}

// A cell whose node or request series are missing (rules not loaded yet, a
// kube-state-metrics that lost its node watch) would look empty and draw every
// tenant: it stays unmeasured, and the engine falls back to the tenant count.
func TestSampleSkipsACellWithoutItsNodeOrRequestSeries(t *testing.T) {
	for _, series := range []string{AllocatableSeries, RequestedSeries} {
		t.Run(series, func(t *testing.T) {
			st := twoCells(time.Unix(1_800_000_000, 0))
			var kept model.Vector
			for _, sm := range st.vectors[series] {
				if sm.Metric["cluster"] != "cell-1" {
					kept = append(kept, sm)
				}
			}
			st.vectors[series] = kept
			s := NewSampler(st, quiet)

			s.SampleOnce(context.Background())

			got, _ := s.CellUsage(context.Background())
			if _, ok := got["cell-1"]; ok {
				t.Fatalf("cell-1 has usage %+v without %s", got["cell-1"], series)
			}
			if _, ok := got["cell-0"]; !ok {
				t.Fatal("cell-0 lost its usage")
			}
		})
	}
}

// A store that does not answer leaves the last samples in place; they age past the
// engine's bound and the decision falls back.
func TestSampleKeepsTheLastSamplesWhenTheStoreFails(t *testing.T) {
	at := time.Unix(1_800_000_000, 0)
	st := twoCells(at)
	s := NewSampler(st, quiet)
	s.SampleOnce(context.Background())

	st.err = errors.New("connection refused")
	s.SampleOnce(context.Background())

	got, _ := s.CellUsage(context.Background())
	if got["cell-0"].SampledAt != at {
		t.Fatalf("cell-0 sampled at %s after a failed round; want the previous sample kept", got["cell-0"].SampledAt)
	}
}

// The snapshot is a copy: a caller cannot change the sampler's state.
func TestCellUsageReturnsACopy(t *testing.T) {
	s := NewSampler(twoCells(time.Unix(1_800_000_000, 0)), quiet)
	s.SampleOnce(context.Background())
	got, _ := s.CellUsage(context.Background())
	delete(got, "cell-0")
	again, _ := s.CellUsage(context.Background())
	if _, ok := again["cell-0"]; !ok {
		t.Fatal("deleting from the snapshot removed the sampler's sample")
	}
}
