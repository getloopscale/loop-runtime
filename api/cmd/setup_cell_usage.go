// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/cellusage"
	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	"github.com/getloopscale/loop-runtime/api/internal/placement/placementadapter"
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

// newCellCapacity builds the engine that measures the cells once for the whole
// process: tenant placement (wirePlacement adds the router) and the admission
// of every deploy and scale against the tenant's cell (#1027). It runs on the
// cross-tenant pool under the placement advisory lock, so the API replicas see
// each other's reservations. Nil without that pool.
func newCellCapacity(ctx context.Context, cfg config.Config, crossTenant *db.PgxAdapter, logger *slog.Logger) *placement.RoundRobinEngine {
	if crossTenant == nil {
		return nil
	}
	cells := &store.PostgresCellStore{DB: crossTenant}
	// A new tenant reserves one default app, from the renderer's own defaults;
	// the reason it is not the plan's ceiling is on WithEntryDemand.
	entry, err := manifests.DefaultAppDemand(cfg.LeanResources)
	if err != nil {
		// The renderer cannot render its own default app: nothing could deploy.
		panic("cell capacity: render the default app's demand: " + err.Error())
	}
	engine := placement.NewRoundRobinEngine(nil, cells, cfg.MaxTenantsPerCell).
		WithLogger(logger).
		WithEntryDemand(placement.Demand(entry)).
		WithEnvironmentDemands(&placementadapter.EnvironmentDemandAdapter{Store: cells}).
		WithSerializer(placement.NewAdvisoryLockSerializer(crossTenant.Pool))
	if ctx != nil {
		engine = withCellUsage(ctx, engine, cfg, logger)
	}
	logger.Info("cell capacity: deploys and scales are admitted against the tenant's cell",
		"entry_cpu_millis", entry.CPUMillis, "entry_memory_bytes", entry.MemoryBytes,
		"reservation_settle", placement.ReservationSettle.String(), "reservation_ttl", placement.ReservationTTL.String())
	return engine
}

// withCellUsage makes placement load-aware (getloopscale/loop-runtime#980): a
// sampler reads each cell's usage from the metrics store, and the engine
// places on the eligible cell with the most free CPU. Without a metrics store
// the engine keeps the tenant-count rule and admits deploys unmeasured, and
// says so at boot.
func withCellUsage(ctx context.Context, engine *placement.RoundRobinEngine, cfg config.Config, logger *slog.Logger) *placement.RoundRobinEngine {
	address := metricsPrometheusURL(cfg)
	if address == "" {
		logger.Error("placement: no metrics store configured (LOOP_RUNTIME_DATA_PLANE_POLLER_PROMETHEUS_URL or LOOP_RUNTIME_PROMETHEUS_ADDRESS); placing by tenant count and admitting deploys without a capacity check")
		return engine
	}
	sampleStore, err := cellusage.NewPrometheusStore(address)
	if err != nil {
		logger.Error("placement: metrics store client not built; placing by tenant count and admitting deploys without a capacity check", "error", err)
		return engine
	}
	sampler := cellusage.NewSampler(sampleStore, logger)
	go sampler.Run(ctx, cellUsageInterval)
	logger.Info("placement: load-aware", "metrics_store", address, "sample_interval", cellUsageInterval.String(),
		"max_age", cellUsageMaxAge.String())
	return engine.WithUsage(sampler, cellUsageMaxAge, time.Now)
}
