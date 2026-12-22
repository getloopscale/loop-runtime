// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/backgroundloops"
	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// backgroundConfig is the configuration a binary loads with the default pool
// settings and these two connection strings.
func backgroundConfig(databaseURL, workerURL string) config.Config {
	return config.Config{
		DatabaseURL: databaseURL, WorkerDatabaseURL: workerURL,
		DBMaxConns: 4, DBMinConns: 1, DBMaxConnIdleTime: 30 * time.Second, DBMaxConnLifetime: time.Hour,
		DBHealthCheckTime: 30 * time.Second, DBConnectTimeout: 5 * time.Second, DBStatementTimeout: "30000",
	}
}

// The controller and the API open the background pool the same way
// (backgroundloops.OpenDatabase): the worker role, whatever DATABASE_URL names,
// and a refusal to start on a pool that cannot cross tenants. Over the request
// pool the source collector would read an empty queue under RLS, with no error.
func TestTheBackgroundPoolSeesTheSourceQueueAcrossTenants(t *testing.T) {
	f := newConsistencyFixture(t, "src-bg-pool")
	ctx := context.Background()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	apiURL := dsnOrSkip(t, "LOOP_RUNTIME_API_DATABASE_URL")
	workerURL := dsnOrSkip(t, "LOOP_RUNTIME_WORKER_DATABASE_URL")

	if pool, err := backgroundloops.OpenDatabase(ctx, backgroundConfig(apiURL, ""), quiet); err == nil {
		pool.Close()
		t.Fatal("the background pool opened on the request role, which cannot see another tenant's rows")
	}

	digest := strings.Repeat("6", 64)
	if err := f.sources.Publish(ctx, f.tenant, sourcearchive.UploadRef(digest), f.record(digest), f.storeObject()); err != nil {
		t.Fatal(err)
	}
	if err := f.deleteTenantOn(ctx, f.db); err != nil {
		t.Fatal(err)
	}
	pool, err := backgroundloops.OpenDatabase(ctx, backgroundConfig(apiURL, workerURL), quiet)
	if err != nil {
		t.Fatalf("open the background pool: %v", err)
	}
	defer pool.Close()
	collector := &sourcearchive.Collector{Store: &store.PostgresSourceArchiveStore{DB: pool}, Objects: f.objects, Bucket: journeyBucket}
	if n, err := collector.RunOnce(ctx); err != nil || n != 1 {
		t.Fatalf("the collector on the background pool removed %d objects (%v); want the deleted team's 1", n, err)
	}
}
