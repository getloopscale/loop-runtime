// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/pkg/naming"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// healthByApp answers each Argo CD application's health on its own.
type healthByApp struct {
	fakeConvergenceSyncClient
	unhealthy map[string]bool
}

func (c *healthByApp) GetAppStatus(_ context.Context, app string, _ []string) (bool, bool, error) {
	return true, !c.unhealthy[app], nil
}

func activeRelease(tenant, project string) db.Release {
	return db.Release{
		ID: "rel-" + project, BuildID: "build-" + project, TenantID: tenant, ProjectID: project,
		Environment: "production", Status: string(statemachine.ReleaseActive),
		Apps: json.RawMessage(`[{"name":"api","rendering":"container"}]`),
	}
}

func healthLoop(rs *fakeConvergenceReleaseStore, sc *healthByApp) *ReleaseConvergenceLoop {
	return NewReleaseConvergenceLoop(rs, newFakeConvergenceEnvTargetStore(), sc, &fakeConvergenceLocker{},
		&fakeConvergenceEventStore{}, "example.com", "", slog.Default(),
		ReleaseConvergenceLoopConfig{Interval: time.Second, HealthInterval: time.Second})
}

func argoApp(t *testing.T, r db.Release) string {
	t.Helper()
	name, err := naming.ArgoAppName(r.TenantID, r.ProjectID, r.Environment)
	if err != nil {
		t.Fatal(err)
	}
	return name
}

// A project deleted while its release was unhealthy left its gauges at 1 until the API
// restarted, and the critical drift alert fired for an environment that was gone (#534).
func TestHealthCheck_AReleaseThatIsGoneLeavesNoGaugeBehind(t *testing.T) {
	gone, stays := activeRelease("tn-gauge-gone", "shop"), activeRelease("tn-gauge-stays", "shop")
	rs := newFakeConvergenceReleaseStore()
	rs.active = []db.Release{gone, stays}
	sc := &healthByApp{unhealthy: map[string]bool{argoApp(t, gone): true, argoApp(t, stays): true}}
	loop := healthLoop(rs, sc)
	drift, divergence := testutil.CollectAndCount(metrics.DriftDetected), testutil.CollectAndCount(metrics.ReleaseStateDivergence)

	loop.healthCheckActiveReleases(context.Background())
	if got := testutil.CollectAndCount(metrics.DriftDetected) - drift; got != 2 {
		t.Fatalf("drift series for two unhealthy releases = %d, want 2", got)
	}

	rs.active = []db.Release{stays}
	loop.healthCheckActiveReleases(context.Background())

	if got := testutil.CollectAndCount(metrics.DriftDetected) - drift; got != 1 {
		t.Errorf("drift series after one release is gone = %d, want 1", got)
	}
	if got := testutil.CollectAndCount(metrics.ReleaseStateDivergence) - divergence; got != 1 {
		t.Errorf("divergence series after one release is gone = %d, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.DriftDetected.WithLabelValues("tn-gauge-stays", "production")); got != 1 {
		t.Errorf("drift of the release still unhealthy = %v, want 1", got)
	}
}

// The drift gauge covers a tenant's environment, which several projects share: a healthy
// project must not hide an unhealthy one checked before it.
func TestHealthCheck_AHealthyProjectDoesNotHideAnUnhealthyOne(t *testing.T) {
	broken, fine := activeRelease("tn-gauge-shared", "broken"), activeRelease("tn-gauge-shared", "fine")
	rs := newFakeConvergenceReleaseStore()
	rs.active = []db.Release{broken, fine}
	loop := healthLoop(rs, &healthByApp{unhealthy: map[string]bool{argoApp(t, broken): true}})

	loop.healthCheckActiveReleases(context.Background())

	if got := testutil.ToFloat64(metrics.DriftDetected.WithLabelValues("tn-gauge-shared", "production")); got != 1 {
		t.Errorf("drift = %v, want 1", got)
	}
}

// failingActiveStore cannot list the active releases.
type failingActiveStore struct{ *fakeConvergenceReleaseStore }

func (failingActiveStore) FindActiveReleases(context.Context, string) ([]db.Release, error) {
	return nil, errors.New("database unavailable")
}

// A read that failed says nothing about the releases, so the gauges keep what they had.
func TestHealthCheck_AFailedReadKeepsTheGauges(t *testing.T) {
	rel := activeRelease("tn-gauge-kept", "shop")
	rs := newFakeConvergenceReleaseStore()
	rs.active = []db.Release{rel}
	loop := healthLoop(rs, &healthByApp{unhealthy: map[string]bool{argoApp(t, rel): true}})
	loop.healthCheckActiveReleases(context.Background())

	loop.releaseStore = failingActiveStore{rs}
	loop.healthCheckActiveReleases(context.Background())

	if got := testutil.ToFloat64(metrics.DriftDetected.WithLabelValues("tn-gauge-kept", "production")); got != 1 {
		t.Errorf("drift after a failed read = %v, want 1", got)
	}
}
