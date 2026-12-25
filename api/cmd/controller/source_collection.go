// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"errors"
	"fmt"

	"github.com/getloopscale/loop-runtime/api/internal/backgroundloops"
	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/objectstore"
)

// withSourceCollection gives the loops the object store source archives live in,
// built as the API builds it. The controller runs the loops when the API does not,
// so without it no source archive would ever be removed: it refuses to start.
func withSourceCollection(cfg config.Config, deps *backgroundloops.Deps) error {
	objects, err := objectstore.FromConfig(cfg.MinIOEndpoint, cfg.MinIOAccessKey, cfg.MinIOSecretKey, cfg.ObjectStoreAWSCredentials)
	if err != nil {
		return fmt.Errorf("source archive object store: %w", err)
	}
	if objects == nil {
		return errors.New("source archive object store: none configured (set MINIO_ENDPOINT with MINIO_ACCESS_KEY and MINIO_SECRET_KEY, or run with an AWS role and no static key); the controller would never remove a source archive")
	}
	if cfg.SourceBucket == "" {
		return errors.New("source archive object store: no source bucket configured")
	}
	deps.SourceObjects, deps.SourceBucket = objects, cfg.SourceBucket
	return nil
}
