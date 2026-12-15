// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/pkg/naming"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// LoopRuntimeCosignSignErrorRate stayed silent while every build failed at its sign step:
// the sign outcome was counted only for workflows that succeeded (#552).
func TestAFailedSignStepCountsAsASignError(t *testing.T) {
	for _, tc := range []struct {
		step string
		want float64
	}{
		{naming.SignStepName("web"), 1},
		{"build-image-web", 0},
		{"", 0},
	} {
		fakes := newReconcileLoopFakes()
		b := defaultBuild("bld-sign-"+tc.step, string(statemachine.BuildRunning))
		fakes.buildStore.builds[b.ID] = b
		fakes.workflow.statusResult = &deploycontracts.WorkflowStatus{
			Phase:      "Failed",
			FinishedAt: time.Now().UTC().Format(time.RFC3339),
			FailedStep: tc.step,
		}
		errorsBefore := testutil.ToFloat64(metrics.CosignSignErrors.WithLabelValues("other"))
		failuresBefore := testutil.ToFloat64(metrics.CosignSignTotal.WithLabelValues("failure"))

		fakes.buildLoop(BuildReconcileLoopConfig{}).reconcileBuild(context.Background(), b)

		if got := testutil.ToFloat64(metrics.CosignSignErrors.WithLabelValues("other")) - errorsBefore; got != tc.want {
			t.Errorf("failed step %q added %v sign errors, want %v", tc.step, got, tc.want)
		}
		if got := testutil.ToFloat64(metrics.CosignSignTotal.WithLabelValues("failure")) - failuresBefore; got != tc.want {
			t.Errorf("failed step %q added %v failed signatures, want %v", tc.step, got, tc.want)
		}
	}
}
