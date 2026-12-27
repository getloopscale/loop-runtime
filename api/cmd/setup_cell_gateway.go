// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/cellgateway"
	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/objectstore"
	"github.com/getloopscale/loop-runtime/api/internal/runresults"
)

// startCellGateway serves the cells' delivery agents on cfg.CellGateway.Addr over mutual
// TLS, on the worker pool: the outbox claims only there. A gateway that cannot load its
// credentials or bind its address stops the start; one that stops serving stops the
// process, so the deployment restarts it.
func startCellGateway(ctx context.Context, cfg config.Config, workerPool *db.PgxAdapter, logger *slog.Logger) error {
	g := cfg.CellGateway
	if g.Addr == "" {
		logger.Warn("cell gateway disabled: LOOP_RUNTIME_CELL_GATEWAY_ADDR is unset")
		return nil
	}
	if workerPool == nil {
		return errors.New("cell gateway: no worker database pool")
	}
	objects, err := objectstore.FromConfig(cfg.MinIOEndpoint, cfg.MinIOAccessKey, cfg.MinIOSecretKey, cfg.ObjectStoreAWSCredentials)
	if err != nil {
		return fmt.Errorf("cell gateway: run outputs object store: %w", err)
	}
	if objects == nil {
		return errors.New("cell gateway: no object store for the run outputs (set MINIO_ENDPOINT with MINIO_ACCESS_KEY and MINIO_SECRET_KEY, or run with an AWS role and no static key)")
	}
	runs := &store.PostgresWorkflowRuns{DB: workerPool}
	results := &runresults.Service{
		Runs: runs, Objects: objects, Bucket: g.RunOutputsBucket, MaxOutputBytes: g.RunOutputMaxBytes,
		Logger: logger.With("component", "run-results"),
	}
	addr, stopped, err := cellgateway.Start(ctx, g.Addr,
		&cellgateway.FileCredentials{CertFile: g.CertFile, KeyFile: g.KeyFile, ClientCAFile: g.ClientCAFile},
		cellgateway.Config{
			TrustDomain:      g.TrustDomain,
			MaxConnectionAge: g.MaxConnectionAge,
			Registry:         &store.PostgresCellRegistry{DB: workerPool},
			Outbox:           &store.PostgresDeliveryOutbox{DB: workerPool},
			Lease:            g.Lease,
			MaxBatch:         int32(g.MaxBatch), //nolint:gosec // validated to 1..1000
			Results:          results,
			Logger:           logger,
		})
	if err != nil {
		return err
	}
	logger.Info("cell gateway serving", "addr", addr.String())
	// One second is the shortest slot of the output deadline's clock.
	go results.Work(ctx, time.Second/2, runs)
	go func() {
		if err, ok := <-stopped; ok {
			logger.Error("cell gateway stopped", "error", err)
			os.Exit(1)
		}
	}()
	return nil
}
