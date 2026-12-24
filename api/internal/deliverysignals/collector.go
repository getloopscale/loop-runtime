// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package deliverysignals exports what the delivery outbox shows of each cell (#1395): how
// many commands wait, how long the oldest due one has been due, and when the cell's agent
// last claimed. A cell whose agent stopped claiming looks like an idle cell from the API's
// side unless these are read; the alerts of prometheusrule-delivery.yaml read them.
package deliverysignals

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/cellgateway"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// Source reads the cells' delivery signals across tenants; *store.PostgresDeliveryOutbox
// on the worker pool is one.
type Source interface {
	CellSignals(ctx context.Context) ([]ports.DeliveryCellSignal, error)
}

// Collector reads the signals every interval and sets the gauges of internal/metrics for
// the cells the gateway serves. It is the only writer of those gauges.
type Collector struct {
	source   Source
	logger   *slog.Logger
	interval time.Duration
	// exported holds the cells that have series, so a cell that leaves the read loses them.
	exported map[string]bool
}

// New returns a collector that reads every interval.
func New(source Source, logger *slog.Logger, interval time.Duration) *Collector {
	return &Collector{source: source, logger: logger, interval: interval, exported: map[string]bool{}}
}

// Start reads at once and then every interval until ctx ends, and then removes every series
// it set: the process that loses the lead stops its loops, and the values it set last must
// not stand for the cells from then on.
func (c *Collector) Start(ctx context.Context) {
	defer c.forget()
	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()
	for {
		if err := c.Collect(ctx); err != nil && ctx.Err() == nil {
			c.logger.Error("delivery signals: read failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Collect reads once and sets the gauges. A read that fails removes every series and is
// counted, so no value outlives what it measured.
func (c *Collector) Collect(ctx context.Context) error {
	signals, err := c.source.CellSignals(ctx)
	if err != nil {
		metrics.DeliverySignalReadFailures.Inc()
		c.forget()
		return fmt.Errorf("delivery signals: %w", err)
	}
	seen := map[string]bool{}
	for _, s := range signals {
		if !cellgateway.Serves(s.Status) {
			continue
		}
		seen[s.CellID] = true
		metrics.DeliveryPendingCommands.WithLabelValues(s.CellID).Set(float64(s.Pending))
		metrics.DeliveryOverdueSeconds.WithLabelValues(s.CellID).Set(age(s.ObservedAt, s.OldestDueAt))
		if s.LastClaimAt.IsZero() {
			metrics.DeliveryLastClaimAgeSeconds.DeleteLabelValues(s.CellID)
		} else {
			metrics.DeliveryLastClaimAgeSeconds.WithLabelValues(s.CellID).Set(age(s.ObservedAt, s.LastClaimAt))
		}
	}
	for cell := range c.exported {
		if !seen[cell] {
			deleteCell(cell)
		}
	}
	c.exported = seen
	return nil
}

// age is how long before now the moment was, 0 for no moment or one ahead of now.
func age(now, moment time.Time) float64 {
	if moment.IsZero() || !moment.Before(now) {
		return 0
	}
	return now.Sub(moment).Seconds()
}

func (c *Collector) forget() {
	for cell := range c.exported {
		deleteCell(cell)
	}
	c.exported = map[string]bool{}
}

func deleteCell(cell string) {
	metrics.DeliveryPendingCommands.DeleteLabelValues(cell)
	metrics.DeliveryOverdueSeconds.DeleteLabelValues(cell)
	metrics.DeliveryLastClaimAgeSeconds.DeleteLabelValues(cell)
}
