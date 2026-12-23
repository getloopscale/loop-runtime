// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// cacheRegistry answers when each app's buildcache tag was last pushed.
type cacheRegistry struct {
	allowingBuildRegistry
	pushedAt map[string]time.Time
	err      error
	asked    []string
}

func (c *cacheRegistry) CachePushedAt(_ context.Context, tenant string, projectRef naming.ProjectRef, app string) (time.Time, bool, error) {
	c.asked = append(c.asked, app)
	if c.err != nil {
		return time.Time{}, false, c.err
	}
	at, ok := c.pushedAt[app]
	return at, ok, nil
}

// After a build succeeds, each app whose image step exported the cache is checked against
// the registry: a buildcache tag pushed after the build started is exported, an older one is
// stale, none is missing, and a registry error is failed. Apps that did not export (reused,
// or --no-cache) are not checked.
func TestCacheExportsAreCheckedAgainstTheBuildsStart(t *testing.T) {
	started := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	build := &db.Build{ID: "b-1", TenantID: "tn-1", ProjectRef: "proj-0a1b2c3d", CreatedAt: started.Add(-time.Minute), StartedAt: &started}
	apps := []deploycontracts.AppRelease{
		{Name: "fresh", CacheExportRequested: true},
		{Name: "old", CacheExportRequested: true},
		{Name: "none", CacheExportRequested: true},
		{Name: "reused", CacheExportRequested: true, ImageReused: true},
		{Name: "nocache"},
	}
	registry := &cacheRegistry{pushedAt: map[string]time.Time{"fresh": started.Add(5 * time.Minute), "old": started.Add(-time.Hour)}}
	o := &BuildOrchestrator{buildRegistry: registry}

	got := o.checkCacheExports(context.Background(), build, apps)

	want := map[string]string{"fresh": cacheExported, "old": cacheStale, "none": cacheMissing}
	if len(got) != len(want) {
		t.Fatalf("results %v, want %v", got, want)
	}
	for app, result := range want {
		if got[app] != result {
			t.Errorf("%s: %q, want %q", app, got[app], result)
		}
	}
	if len(registry.asked) != 3 {
		t.Errorf("asked about %v, want only the apps that exported", registry.asked)
	}

	registry.err = errors.New("AccessDenied")
	if got := o.checkCacheExports(context.Background(), build, apps[:1]); got["fresh"] != cacheCheckFailed {
		t.Errorf("a registry error: %v", got)
	}
	// A registry that cannot tell (not ECR) checks nothing.
	if got := (&BuildOrchestrator{buildRegistry: allowingBuildRegistry{}}).checkCacheExports(context.Background(), build, apps); len(got) != 0 {
		t.Errorf("a registry without the check: %v", got)
	}
}
