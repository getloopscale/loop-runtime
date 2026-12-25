// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
)

// The loop recorded a tick only when it found a build, so the stale-loop alert fired two
// minutes after the last build of an idle platform (#534).
func TestReconcileLoop_AnIdleTickCountsAsASuccess(t *testing.T) {
	last := metrics.ReconcileLoopLastSuccess.WithLabelValues("build")
	last.Set(0)

	newReconcileLoopFakes().buildLoop(BuildReconcileLoopConfig{}).reconcile(context.Background())

	if testutil.ToFloat64(last) == 0 {
		t.Error("a tick that found no build did not record its success")
	}
}

func TestReconcileLoop_ATickThatCannotReadTheBuildsIsNotASuccess(t *testing.T) {
	last := metrics.ReconcileLoopLastSuccess.WithLabelValues("build")
	last.Set(0)
	fakes := newReconcileLoopFakes()
	fakes.buildStore.findActiveErr = errors.New("database unavailable")

	fakes.buildLoop(BuildReconcileLoopConfig{}).reconcile(context.Background())

	if got := testutil.ToFloat64(last); got != 0 {
		t.Errorf("a tick that could not read the builds recorded a success at %v", got)
	}
}

// The release comes minutes after the loop first sees its build, so a first failed release
// has a series to be counted against (#556).
func TestReconcileLoop_ABuildExportsTheFailuresOfItsRelease(t *testing.T) {
	fakes := newReconcileLoopFakes()
	fakes.buildStore.builds["b-1"] = &db.Build{ID: "b-1", TenantID: "tn-a", Environment: "failures-env", Status: "QUEUED"}
	before := testutil.CollectAndCount(metrics.ReleaseAppAttestationSaveFailTotal)

	fakes.buildLoop(BuildReconcileLoopConfig{}).reconcile(context.Background())

	if got := testutil.CollectAndCount(metrics.ReleaseAppAttestationSaveFailTotal) - before; got != 1 {
		t.Errorf("the tick exported %d attestation failure series, want 1", got)
	}
}
