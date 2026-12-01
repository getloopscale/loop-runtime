// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"io"
	"log/slog"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/objectstore"
)

func completeReportDeps(t *testing.T) reportDeps {
	t.Helper()
	objects, err := objectstore.NewS3Store("http://127.0.0.1:9000", "ak", "sk")
	if err != nil {
		t.Fatal(err)
	}
	return reportDeps{requestPool: &db.PgxAdapter{}, workerPool: &db.PgxAdapter{}, objects: objects, serviceSecret: "s"}
}

func TestReportsAreBuiltWhenEveryDependencyIsPresent(t *testing.T) {
	routes := setupReports(config.Config{ReportsHost: "reports.staging.getloopscale.app", StaticAssetsBucket: "assets"}, completeReportDeps(t),
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if routes == nil || routes.Handler == nil || routes.Content == nil || routes.Count == nil {
		t.Fatalf("setupReports = %+v, want the handler, the content host and the counter", routes)
	}
}

func TestReportsStayOffWithoutAnyOfTheirDependencies(t *testing.T) {
	silent := slog.New(slog.NewTextHandler(io.Discard, nil))
	withHost := config.Config{ReportsHost: "reports.staging.getloopscale.app", StaticAssetsBucket: "assets"}
	cases := map[string]func(*config.Config, *reportDeps){
		"no content host":         func(c *config.Config, _ *reportDeps) { c.ReportsHost = "" },
		"no worker pool":          func(_ *config.Config, d *reportDeps) { d.workerPool = nil },
		"no request pool":         func(_ *config.Config, d *reportDeps) { d.requestPool = nil },
		"no object store":         func(_ *config.Config, d *reportDeps) { d.objects = nil },
		"no service auth secret":  func(_ *config.Config, d *reportDeps) { d.serviceSecret = "" },
		"no static assets bucket": func(c *config.Config, _ *reportDeps) { c.StaticAssetsBucket = "" },
	}
	for name, breakIt := range cases {
		cfg, deps := withHost, completeReportDeps(t)
		breakIt(&cfg, &deps)
		if routes := setupReports(cfg, deps, silent); routes != nil {
			t.Errorf("%s: setupReports built the routes", name)
		}
	}
}
