// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"log/slog"
	"os"

	"github.com/getloopscale/loop-runtime/api/internal/artifacts"
	"github.com/getloopscale/loop-runtime/api/internal/artifacts/artifactshttp"
	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/server"
)

// artifactDeps are what shared artifacts are built from. Each one missing leaves
// the artifact routes unregistered, recorded as the artifacts surfaces.
type artifactDeps struct {
	requestPool db.DBTX
	// workerPool opens an artifact shared across tenants.
	workerPool db.DBTX
	// objects must also be able to read and delete (artifacts.Blobs); the
	// static-key and AWS stores both can.
	objects any
	// serviceSecret is LOOP_RUNTIME_SERVICE_AUTH_SECRET, from which the key that
	// signs content URLs is derived, so artifacts need no secret of their own.
	serviceSecret string
}

// setupArtifacts builds the artifact routes, or returns nil with the reason
// logged when a dependency is missing. Artifacts are kept in the static assets
// bucket, which has no expiration rule; the builds bucket expires its objects
// after 30 days (infra-live _envcommon/storage-s3.hcl).
func setupArtifacts(cfg config.Config, deps artifactDeps, logger *slog.Logger) *server.ArtifactRoutes {
	blobs, blobsOK := deps.objects.(artifacts.Blobs)
	missing := ""
	switch {
	case cfg.ArtifactsHost == "":
		missing = "LOOP_RUNTIME_ARTIFACTS_HOST"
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
		logger.Info("shared artifacts disabled", "missing", missing)
		return nil
	}
	key := artifacts.DeriveContentKey(deps.serviceSecret)
	artifactStore := store.NewArtifactStoreSqlc(deps.requestPool)
	logger.Info("shared artifacts enabled", "content_host", cfg.ArtifactsHost, "bucket", cfg.StaticAssetsBucket)
	return &server.ArtifactRoutes{
		Handler: artifactshttp.NewHandler(artifactshttp.Deps{
			Store: artifactStore, Finder: store.NewArtifactFinderSqlc(deps.workerPool), Blobs: blobs,
			Bucket: cfg.StaticAssetsBucket, ContentKey: key, ContentHost: cfg.ArtifactsHost,
		}),
		Content: artifactshttp.NewContentHandler(artifactshttp.ContentDeps{
			Blobs: blobs, Bucket: cfg.StaticAssetsBucket, ContentKey: key,
			ContentHost: cfg.ArtifactsHost, FrameAncestors: cfg.ArtifactsFrameAncestors,
		}),
		Count: artifactStore.CountByTenant,
	}
}

// newArtifactDeps collects the artifact dependencies main has, leaving nil what
// a boot without a database does not build.
func newArtifactDeps(requestPool, workerPool *db.PgxAdapter, stores *StoreDeps) artifactDeps {
	deps := artifactDeps{serviceSecret: os.Getenv("LOOP_RUNTIME_SERVICE_AUTH_SECRET")}
	if requestPool != nil && workerPool != nil {
		deps.requestPool, deps.workerPool = requestPool, workerPool
	}
	if stores != nil && stores.ObjUploader != nil {
		deps.objects = stores.ObjUploader
	}
	return deps
}
