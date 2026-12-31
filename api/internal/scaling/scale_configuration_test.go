// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scaling

import (
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

func i32(v int32) *int32 { return &v }

// Every config the scale handler saves is a canonical change of scale, and the change saves
// the same row back; the app it renders is the one a deploy renders from the saved row.
func TestAScaleChangeIsTheSavedRowInAnotherForm(t *testing.T) {
	for _, row := range []store.ScalingConfig{
		{AppName: "web", MinReplicas: 3, MaxReplicas: 3},
		{AppName: "web", MinReplicas: 2, MaxReplicas: 2, TargetCPUPct: i32(80), TargetMemoryPct: i32(80)},
		{AppName: "web", MinReplicas: 1, MaxReplicas: 10, TargetCPUPct: i32(70), TargetMemoryPct: i32(85)},
		{AppName: "web", MinReplicas: 0, MaxReplicas: 4, TargetCPUPct: i32(80), TargetMemoryPct: i32(80), ScaleToZero: true},
	} {
		c := ScaleConfigurationOf(row)
		if _, err := ports.CanonicalScaleConfiguration(c); err != nil {
			t.Errorf("row %+v: change %+v is not canonical: %v", row, c, err)
			continue
		}
		back := ScalingRow(c)
		back.AppName = row.AppName
		if back.MinReplicas != row.MinReplicas || back.MaxReplicas != row.MaxReplicas || back.ScaleToZero != row.ScaleToZero ||
			!sameTarget(back.TargetCPUPct, row.TargetCPUPct) || !sameTarget(back.TargetMemoryPct, row.TargetMemoryPct) {
			t.Errorf("row %+v saved back as %+v", row, back)
		}
		app := ScaledManifestApp(manifests.AppManifestInput{Name: "web", Replicas: 1}, c)
		want := applyScalingRow(deploycontracts.AppSpec{}, &row)
		if app.Replicas != want.Replicas || (app.Autoscaling == nil) != (want.Autoscaling == nil) ||
			(app.Autoscaling != nil && (app.Autoscaling.MinReplicas != want.Autoscaling.MinReplicas ||
				app.Autoscaling.MaxReplicas != want.Autoscaling.MaxReplicas || app.Autoscaling.TargetCPU != want.Autoscaling.TargetCPU ||
				app.Autoscaling.TargetMemory != want.Autoscaling.TargetMemory)) {
			t.Errorf("row %+v renders %+v (%+v), a deploy renders %+v (%+v)", row, app, app.Autoscaling, want, want.Autoscaling)
		}
	}
}

func sameTarget(a, b *int32) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}
