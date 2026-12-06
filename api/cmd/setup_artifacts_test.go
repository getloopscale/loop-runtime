// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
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

func completeArtifactDeps(t *testing.T) artifactDeps {
	t.Helper()
	objects, err := objectstore.NewS3Store("http://127.0.0.1:9000", "ak", "sk")
	if err != nil {
		t.Fatal(err)
	}
	return artifactDeps{requestPool: &db.PgxAdapter{}, workerPool: &db.PgxAdapter{}, objects: objects, serviceSecret: "s"}
}

func TestArtifactsAreBuiltWhenEveryDependencyIsPresent(t *testing.T) {
	routes := setupArtifacts(config.Config{ArtifactsHost: "artifacts.staging.getloopscale.app", StaticAssetsBucket: "assets"}, completeArtifactDeps(t),
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if routes == nil || routes.Handler == nil || routes.Content == nil || routes.Count == nil {
		t.Fatalf("setupArtifacts = %+v, want the handler, the content host and the counter", routes)
	}
}

func TestArtifactsStayOffWithoutAnyOfTheirDependencies(t *testing.T) {
	silent := slog.New(slog.NewTextHandler(io.Discard, nil))
	withHost := config.Config{ArtifactsHost: "artifacts.staging.getloopscale.app", StaticAssetsBucket: "assets"}
	cases := map[string]func(*config.Config, *artifactDeps){
		"no content host":         func(c *config.Config, _ *artifactDeps) { c.ArtifactsHost = "" },
		"no worker pool":          func(_ *config.Config, d *artifactDeps) { d.workerPool = nil },
		"no request pool":         func(_ *config.Config, d *artifactDeps) { d.requestPool = nil },
		"no object store":         func(_ *config.Config, d *artifactDeps) { d.objects = nil },
		"no service auth secret":  func(_ *config.Config, d *artifactDeps) { d.serviceSecret = "" },
		"no static assets bucket": func(c *config.Config, _ *artifactDeps) { c.StaticAssetsBucket = "" },
	}
	for name, breakIt := range cases {
		cfg, deps := withHost, completeArtifactDeps(t)
		breakIt(&cfg, &deps)
		if routes := setupArtifacts(cfg, deps, silent); routes != nil {
			t.Errorf("%s: setupArtifacts built the routes", name)
		}
	}
}
