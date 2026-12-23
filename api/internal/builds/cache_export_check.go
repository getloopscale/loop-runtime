// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"log/slog"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// CacheExportChecker is a build registry that can tell when an app's build cache was last
// pushed (the buildcache tag). A registry without it is not checked.
type CacheExportChecker interface {
	CachePushedAt(ctx context.Context, tenant string, projectRef naming.ProjectRef, app string) (time.Time, bool, error)
}

// Results of a cache export check (loop_runtime_build_cache_exports_total{result}).
const (
	cacheExported    = "exported"
	cacheStale       = "stale"
	cacheMissing     = "missing"
	cacheCheckFailed = "failed"
)

// checkCacheExports compares, for each app whose image step exported the cache, the push
// time of its buildcache tag with the build's start. The export runs with ignore-error, so
// a tag older than the build (stale) or no tag (missing) is how a failed export shows; each
// is logged with the reason and counted. It returns the result of each app it checked.
func (o *BuildOrchestrator) checkCacheExports(ctx context.Context, build *db.Build, apps []deploycontracts.AppRelease) map[string]string {
	checker, ok := o.buildRegistry.(CacheExportChecker)
	if !ok || build == nil {
		return nil
	}
	started := build.CreatedAt
	if build.StartedAt != nil {
		started = *build.StartedAt
	}
	results := map[string]string{}
	for _, app := range apps {
		if !app.CacheExportRequested || app.ImageReused {
			continue
		}
		log := slog.With("build_id", build.ID, "tenant_id", build.TenantID, "app", app.Name)
		pushedAt, found, err := checker.CachePushedAt(ctx, build.TenantID, naming.ProjectRef(build.ProjectRef), app.Name)
		result := cacheExported
		switch {
		case err != nil:
			result = cacheCheckFailed
			log.Warn("build cache: could not read the cache tag of the app", "error", err)
		case !found:
			result = cacheMissing
			log.Warn("build cache: the build exported no cache for the app; the next build starts cold", "reason", "no buildcache tag in the repository")
		case pushedAt.Before(started):
			result = cacheStale
			log.Warn("build cache: the build's cache export did not reach the registry; the next build reuses an older cache",
				"reason", "the buildcache tag was pushed before the build started", "pushed_at", pushedAt, "build_started_at", started)
		}
		metrics.BuildCacheExports.WithLabelValues(result).Inc()
		results[app.Name] = result
	}
	return results
}
