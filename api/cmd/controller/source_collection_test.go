// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"io"
	"log/slog"
	"slices"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/backgroundloops"
	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
)

// When the controller runs the background loops, the API runs none, so the
// controller's loops must collect source archives: nothing else removes them.
func TestTheControllerCollectsSourceArchives(t *testing.T) {
	cfg := config.Config{
		BaseDomain: "example.test", SourceBucket: "loop-runtime-builds",
		MinIOEndpoint: "http://minio.test:9000", MinIOAccessKey: "access", MinIOSecretKey: "secret-key",
	}
	deps := backgroundloops.Deps{WorkerPool: &db.PgxAdapter{}}
	if err := withSourceCollection(cfg, &deps); err != nil {
		t.Fatalf("withSourceCollection: %v", err)
	}
	if deps.SourceObjects == nil || deps.SourceBucket != "loop-runtime-builds" {
		t.Fatalf("the controller's loops got objects %v in bucket %q; want the configured store and bucket", deps.SourceObjects, deps.SourceBucket)
	}
	names := []string{}
	for _, l := range backgroundloops.Build(cfg, deps, slog.New(slog.NewTextHandler(io.Discard, nil))) {
		names = append(names, l.Name)
	}
	if !slices.Contains(names, "source-archive-collector") {
		t.Fatalf("the controller runs %v, without the source archive collector", names)
	}
}

func TestTheControllerRefusesToStartWithoutObjectStorage(t *testing.T) {
	deps := backgroundloops.Deps{WorkerPool: &db.PgxAdapter{}}
	if err := withSourceCollection(config.Config{SourceBucket: "loop-runtime-builds"}, &deps); err == nil {
		t.Fatal("the controller started its loops with no object storage to collect sources from")
	}
}
