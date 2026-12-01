// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"log/slog"
	"os"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/reports"
	"github.com/getloopscale/loop-runtime/api/internal/reports/reportshttp"
	"github.com/getloopscale/loop-runtime/api/internal/server"
)

// reportDeps are what shared reports are built from. Each one missing leaves
// the report routes unregistered, recorded as the reports surfaces.
type reportDeps struct {
	requestPool db.DBTX
	// workerPool opens a report shared across tenants.
	workerPool db.DBTX
	// objects must also be able to read and delete (reports.Blobs); the
	// static-key and AWS stores both can.
	objects any
	// serviceSecret is LOOP_RUNTIME_SERVICE_AUTH_SECRET, from which the key that
	// signs content URLs is derived, so reports need no secret of their own.
	serviceSecret string
}

// setupReports builds the report routes, or returns nil with the reason
// logged when a dependency is missing. Reports are kept in the static assets
// bucket, which has no expiration rule; the builds bucket expires its objects
// after 30 days (infra-live _envcommon/storage-s3.hcl).
func setupReports(cfg config.Config, deps reportDeps, logger *slog.Logger) *server.ReportRoutes {
	blobs, blobsOK := deps.objects.(reports.Blobs)
	missing := ""
	switch {
	case cfg.ReportsHost == "":
		missing = "LOOP_RUNTIME_REPORTS_HOST"
	case deps.requestPool == nil || deps.workerPool == nil:
		missing = "the database"
	case !blobsOK || blobs == nil:
		missing = "an object store that can read and delete"
	case deps.serviceSecret == "":
		missing = "LOOP_RUNTIME_SERVICE_AUTH_SECRET"
	case cfg.StaticAssetsBucket == "":
		missing = "STATIC_ASSETS_BUCKET"
	}
	if missing != "" {
		logger.Info("shared reports disabled", "missing", missing)
		return nil
	}
	key := reports.DeriveContentKey(deps.serviceSecret)
	reportStore := store.NewReportStoreSqlc(deps.requestPool)
	logger.Info("shared reports enabled", "content_host", cfg.ReportsHost, "bucket", cfg.StaticAssetsBucket)
	return &server.ReportRoutes{
		Handler: reportshttp.NewHandler(reportshttp.Deps{
			Store: reportStore, Finder: store.NewReportFinderSqlc(deps.workerPool), Blobs: blobs,
			Bucket: cfg.StaticAssetsBucket, ContentKey: key, ContentHost: cfg.ReportsHost,
		}),
		Content: reportshttp.NewContentHandler(reportshttp.ContentDeps{
			Blobs: blobs, Bucket: cfg.StaticAssetsBucket, ContentKey: key,
			ContentHost: cfg.ReportsHost, FrameAncestors: cfg.ReportsFrameAncestors,
		}),
		Count: reportStore.CountByTenant,
	}
}

// newReportDeps collects the report dependencies main has, leaving nil what
// a boot without a database does not build.
func newReportDeps(requestPool, workerPool *db.PgxAdapter, stores *StoreDeps) reportDeps {
	deps := reportDeps{serviceSecret: os.Getenv("LOOP_RUNTIME_SERVICE_AUTH_SECRET")}
	if requestPool != nil && workerPool != nil {
		deps.requestPool, deps.workerPool = requestPool, workerPool
	}
	if stores != nil && stores.ObjUploader != nil {
		deps.objects = stores.ObjUploader
	}
	return deps
}
