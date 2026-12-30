// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import "encoding/hex"

// cacheReuseProjectPrefix starts the name of the journey's own project; it is deleted at the
// end. Each run adds a random suffix, so a project and signed images an interrupted run left
// behind are never this run's: the bundles name the project, and an image of a leftover
// source would be reused instead of built.
// It stays short: the production namespace loop-runtime-<tenant>-<project>-production must fit
// 63 characters, which leaves a project 19 with a tenant id of 19 (#1947).
const cacheReuseProjectPrefix = "reuse-"

// CacheReuseProjectName is the name of the build-cache-reuse journey's project for a run of
// random bytes.
func CacheReuseProjectName(run []byte) string {
	return cacheReuseProjectPrefix + hex.EncodeToString(run)
}
