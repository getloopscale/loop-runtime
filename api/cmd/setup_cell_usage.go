// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/api/internal/cellusage"
	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/k8s"
	"github.com/getloopscale/loop-runtime/api/internal/metering"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
)

const (
	// cellUsageInterval is how often each cell's nodes and pods are read.
	cellUsageInterval = 30 * time.Second
	// cellUsageMaxAge is the oldest sample placement compares. Four missed
	// rounds: a cell that cannot be read for two minutes makes the decision
	// fall back to the tenant count, logged and counted.
	cellUsageMaxAge = 2 * time.Minute
)

// cellRouterResolver is the part of the cell router the cell clients need.
type cellRouterResolver interface {
	placement.Router
	Resolve(ctx context.Context, cellID string) (*placement.CellConfig, error)
}

// withCellUsage makes placement load-aware (getloopscale/loop-runtime#980): a
// sampler reads each connected cell's nodes and pods through the cell's
// ClusterCredential, and the engine places on the eligible cell with the most
// free CPU. Without a cell client the engine keeps the tenant-count rule and
// says so at boot.
func withCellUsage(ctx context.Context, engine *placement.RoundRobinEngine, cfg config.Config, router placement.Router, logger *slog.Logger) *placement.RoundRobinEngine {
	engine = engine.WithLogger(logger)
	resolver, ok := router.(cellRouterResolver)
	if !ok || router == nil {
		logger.Error("placement: no cell router, placing by tenant count")
		return engine
	}
	secrets, err := cellSecretReader(cfg)
	if err != nil {
		logger.Error("placement: cannot read cell credentials, placing by tenant count", "error", err)
		return engine
	}
	sampler := cellusage.NewSampler(resolver, metering.NewSecretCellClientProvider(resolver, secrets), logger)
	go sampler.Run(ctx, cellUsageInterval)
	logger.Info("placement: load-aware", "sample_interval", cellUsageInterval.String(), "max_age", cellUsageMaxAge.String(),
		"tenant_reserve_millicpu", placement.DefaultTenantReserveMillis)
	return engine.WithUsage(sampler, cellUsageMaxAge, time.Now)
}

// cellSecretReader reads the kubeconfig Secrets the ClusterCredentials name, in
// the core cluster.
func cellSecretReader(cfg config.Config) (ctrlclient.Reader, error) {
	restCfg, err := k8s.RestConfig(cfg.MgmtKubeconfig, cfg.MgmtKubeContext)
	if err != nil {
		return nil, fmt.Errorf("core rest config: %w", err)
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("register corev1: %w", err)
	}
	c, err := ctrlclient.New(restCfg, ctrlclient.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("core client: %w", err)
	}
	return c, nil
}
