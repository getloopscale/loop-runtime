// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package backgroundloops

import (
	"context"
	"log/slog"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
)

// PoolConfig is the pool configuration of the background loops.
func PoolConfig(cfg config.Config) db.PoolConfig {
	return db.PoolConfig{
		MaxConns:          cfg.DBMaxConns,
		MinConns:          cfg.DBMinConns,
		MaxConnIdleTime:   cfg.DBMaxConnIdleTime,
		MaxConnLifetime:   cfg.DBMaxConnLifetime,
		HealthCheckPeriod: cfg.DBHealthCheckTime,
		ConnectTimeout:    cfg.DBConnectTimeout,
		StatementTimeout:  cfg.DBStatementTimeout,
	}
}

// OpenDatabase opens the pool the background loops run on, the one way the API
// and the controller open it: on EffectiveWorkerDatabaseURL, and refused unless
// the pool can cross tenants through a named policy
// (db.AssertBackgroundPoolCrossTenant). Under the fail-closed RLS of migration
// 000062 a pool that cannot would make every sweep read nothing, with no error.
func OpenDatabase(ctx context.Context, cfg config.Config, logger *slog.Logger) (*db.PgxAdapter, error) {
	adapter, err := db.NewPool(ctx, cfg.EffectiveWorkerDatabaseURL(), PoolConfig(cfg))
	if err != nil {
		return nil, err
	}
	if err := db.AssertBackgroundPoolCrossTenant(ctx, adapter.Pool); err != nil {
		adapter.Close()
		return nil, err
	}
	// The posture is logged, not merely asserted: an operator reading the boot
	// output can see which policy grants the traversal.
	if posture, err := db.MeasureBackgroundReach(ctx, adapter.Pool, "audit_log"); err == nil {
		logger.Info("background pool cross-tenant reach verified",
			"role", posture.Role, "policy", posture.Policy, "worker_role_configured", cfg.WorkerRoleEnabled())
	}
	return adapter, nil
}
