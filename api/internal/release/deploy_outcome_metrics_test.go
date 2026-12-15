// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// The deploy SLO read a status the API never wrote, and the rollback SLO a counter nothing
// incremented (#544, #548). These tests hold the statuses infra/sloth selects.

func deploysCounted(tenant, env, status string) float64 {
	return testutil.ToFloat64(metrics.DeploysTotal.WithLabelValues(tenant, env, status))
}

func TestDeployOutcome_AnActivationCountsOneSuccess(t *testing.T) {
	f := newKernelFixture()
	f.rel.TenantID = "tn-outcome-live"
	before := deploysCounted(f.rel.TenantID, f.rel.Environment, "success")

	if err := f.activate(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got := deploysCounted(f.rel.TenantID, f.rel.Environment, "success") - before; got != 1 {
		t.Errorf("successes = %v, want 1", got)
	}
}

// The transaction of an activation that fails is rolled back and tried again, so it is not
// an outcome yet.
func TestDeployOutcome_AnActivationThatFailsCountsNothing(t *testing.T) {
	f := newKernelFixture()
	f.rel.TenantID = "tn-outcome-retried"
	f.outbox = failingDeployEventStore{}

	if err := f.activate(context.Background()); err == nil {
		t.Fatal("expected the activation to fail")
	}

	if got := deploysCounted(f.rel.TenantID, f.rel.Environment, "success"); got != 0 {
		t.Errorf("successes = %v, want 0", got)
	}
}

func TestDeployOutcome_ATimedOutReleaseIsCountedByWhoseFaultItIs(t *testing.T) {
	workload := "proj-1-api"
	for _, tc := range []struct {
		name, tenant, want string
		failure            *deploycontracts.ProbeFailure
	}{
		{"the app answers its probe with 404", "tn-outcome-probe", "app_unhealthy", &deploycontracts.ProbeFailure{
			Workload: workload, Container: "app", Reason: "Unhealthy", Count: 54,
			Message: "Startup probe failed: HTTP probe failed with statuscode: 404"}},
		{"the app crashes", "tn-outcome-crash", "app_unhealthy", &deploycontracts.ProbeFailure{
			Workload: workload, Container: "app", Reason: "BackOff", Count: 9,
			Message: "Back-off restarting failed container app in pod web-1"}},
		{"the image cannot be pulled", "tn-outcome-pull", "failed", &deploycontracts.ProbeFailure{
			Workload: workload, Container: "app", Reason: "BackOff", Count: 9,
			Message: `Back-off pulling image "registry/app@sha256:0"`}},
		{"nothing explains it", "tn-outcome-unknown", "failed", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVerifyFixture(&verifySyncClient{}, 10*time.Minute, func(r *db.Release) { r.TenantID = tc.tenant })
			var found []deploycontracts.ProbeFailure
			if tc.failure != nil {
				found = append(found, *tc.failure)
			}
			f.loop.diagnostics = probeFailuresFake(found)

			f.verify()

			for _, status := range []string{"failed", "app_unhealthy"} {
				want := 0.0
				if status == tc.want {
					want = 1
				}
				if got := deploysCounted(tc.tenant, "production", status); got != want {
					t.Errorf("%s = %v, want %v", status, got, want)
				}
			}
		})
	}
}

type probeFailuresFake []deploycontracts.ProbeFailure

func (p probeFailuresFake) ProbeFailures(context.Context, string, []string) ([]deploycontracts.ProbeFailure, error) {
	return p, nil
}

func TestDeployOutcome_AReapedReleaseCountsAsFailed(t *testing.T) {
	rs := newFakeReleaseStoreReaper()
	rs.releases["rel-r"] = &db.Release{ID: "rel-r", TenantID: "tn-outcome-reaped", ProjectID: "proj-1",
		Environment: "production", Status: "PENDING", BuildID: "build-r"}
	stale := &fakeStaleReleaseChecker{result: []StaleRelease{{ID: "rel-r", State: statemachine.RPhPending,
		Event: statemachine.RPEventSyncTimeout, TenantID: "tn-outcome-reaped", ProjectID: "proj-1",
		Environment: "production", BuildID: "build-r"}}}

	NewReleaseReaper(rs, stale, &fakeLockerReleaseReaper{}, &fakeEventStoreReleaseReaper{},
		slog.Default(), DefaultReleaseReaperConfig()).ReapOnce(context.Background())

	if got := deploysCounted("tn-outcome-reaped", "production", "failed"); got != 1 {
		t.Errorf("failures = %v, want 1", got)
	}
}

func TestRollbackOutcome_EachRollbackIsCountedOnce(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(*rollbackFixture)
		want    string
	}{
		{"confirmed", func(*rollbackFixture) {}, "success"},
		{"sync not confirmed", func(f *rollbackFixture) { f.delivery.awaitErr = errors.New("sync timeout") }, "failed"},
		{"delivery refused", func(f *rollbackFixture) { f.delivery.startErr = errors.New("git push refused") }, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRollbackFixture(t)
			tc.arrange(f)
			close(f.delivery.release)
			count := func(status string) float64 {
				return testutil.ToFloat64(metrics.RollbacksTotal.WithLabelValues(fixtureRequest.TenantID, fixtureRequest.Environment, status))
			}
			success, failed := count("success"), count("failed")

			_, _ = f.orch.Rollback(context.Background(), fixtureRequest)
			f.orch.Wait()

			got := map[string]float64{"success": count("success") - success, "failed": count("failed") - failed}
			for status, n := range got {
				if want := map[bool]float64{true: 1}[status == tc.want]; n != want {
					t.Errorf("%s = %v, want %v", status, n, want)
				}
			}
		})
	}
}
