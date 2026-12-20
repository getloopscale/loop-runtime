// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/cellusage"
	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
)

const (
	// cellUsageInterval is how often the cells' recorded series are read.
	cellUsageInterval = 30 * time.Second
	// cellUsageMaxAge is the oldest kube-state-metrics sample placement
	// compares: the agents scrape every minute and the store records every
	// minute, so a healthy cell's sample is under about two minutes old. A cell
	// older than this makes the decision fall back to the tenant count, logged
	// and counted.
	cellUsageMaxAge = 3 * time.Minute
)

// withCellUsage makes placement load-aware (getloopscale/loop-runtime#980): a
// sampler reads each cell's usage from the metrics store, and the engine
// places on the eligible cell with the most free CPU. Without a metrics store
// the engine keeps the tenant-count rule and says so at boot.
func withCellUsage(ctx context.Context, engine *placement.RoundRobinEngine, cfg config.Config, logger *slog.Logger) *placement.RoundRobinEngine {
	engine = engine.WithLogger(logger)
	address := metricsPrometheusURL(cfg)
	if address == "" {
		logger.Error("placement: no metrics store configured (LOOP_RUNTIME_DATA_PLANE_POLLER_PROMETHEUS_URL or LOOP_RUNTIME_PROMETHEUS_ADDRESS); placing by tenant count")
		return engine
	}
	store, err := cellusage.NewPrometheusStore(address)
	if err != nil {
		logger.Error("placement: metrics store client not built; placing by tenant count", "error", err)
		return engine
	}
	sampler := cellusage.NewSampler(store, logger)
	go sampler.Run(ctx, cellUsageInterval)
	logger.Info("placement: load-aware", "metrics_store", address, "sample_interval", cellUsageInterval.String(),
		"max_age", cellUsageMaxAge.String(), "tenant_reserve_millicpu", placement.DefaultTenantReserveMillis)
	return engine.WithUsage(sampler, cellUsageMaxAge, time.Now)
}
