// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// How loop-runtime-api acts on tenant image repositories: through a session of the
// tenant-registry role per tenant, and by creating each repository before a build pushes
// (getloopscale/loop-runtime#1251, #1233).
var (
	// TenantRegistrySessions counts how loop-runtime-api got the session of a tenant it acts on
	// the tenant's repositories with: assumed (a new AssumeRole; a cached session is not counted), failed.
	TenantRegistrySessions = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "loop_runtime_tenant_registry_sessions_total",
		Help: "Sessions of the tenant-registry role loop-runtime-api used, by result (assumed, failed).",
	}, []string{"result"})

	// TenantRepositoriesEnsured counts the tenant repositories a build made sure of before
	// its push: created, existed (same owner), failed.
	TenantRepositoriesEnsured = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "loop_runtime_tenant_repositories_ensured_total",
		Help: "Tenant image repositories made sure of before a build pushes, by result (created, existed, failed).",
	}, []string{"result"})

	// BuildCacheExports counts the cache exports of succeeded builds by what the registry
	// shows: exported (the buildcache tag was pushed after the build started), stale (older),
	// missing (no tag), failed (the registry could not be read).
	BuildCacheExports = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "loop_runtime_build_cache_exports_total",
		Help: "Build cache exports of succeeded builds, by what the registry shows (exported, stale, missing, failed).",
	}, []string{"result"})
)
