// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scaling

import (
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The change of scale an environment registered for delivery carries through the outbox
// (ports.ScaleConfiguration) is the saved row of app_scaling_config in another form: both are
// rendered by applyScalingRow, so a scale delivered through the outbox and the same scale read
// back by a later deploy render the same workload.

// ScalingRow is the saved row c stands for: fixed replicas are equal bounds, and a minimum of
// zero under a positive maximum is scale to zero.
func ScalingRow(c ports.ScaleConfiguration) store.ScalingConfig {
	row := store.ScalingConfig{TargetCPUPct: int32Ptr(c.TargetCPUPct), TargetMemoryPct: int32Ptr(c.TargetMemoryPct)}
	if c.Replicas != nil {
		row.MinReplicas, row.MaxReplicas = int32(*c.Replicas), int32(*c.Replicas)
		return row
	}
	if c.MinReplicas != nil {
		row.MinReplicas = int32(*c.MinReplicas)
	}
	if c.MaxReplicas != nil {
		row.MaxReplicas = int32(*c.MaxReplicas)
	}
	row.ScaleToZero = row.MinReplicas == 0 && row.MaxReplicas > 0
	return row
}

// ScaleConfigurationOf is the change of scale that saves row for app: the inverse of
// ScalingRow.
func ScaleConfigurationOf(row store.ScalingConfig) ports.ScaleConfiguration {
	c := ports.ScaleConfiguration{App: row.AppName}
	if row.MinReplicas == row.MaxReplicas && !row.ScaleToZero && row.TargetCPUPct == nil && row.TargetMemoryPct == nil {
		replicas := int(row.MinReplicas)
		c.Replicas = &replicas
		return c
	}
	minReplicas, maxReplicas := int(row.MinReplicas), int(row.MaxReplicas)
	c.MinReplicas, c.MaxReplicas = &minReplicas, &maxReplicas
	c.TargetCPUPct, c.TargetMemoryPct = intPtr(row.TargetCPUPct), intPtr(row.TargetMemoryPct)
	return c
}

// ScaledManifestApp is app rendered with the change of scale c, as a deploy renders the same
// scale saved (applyScalingRow, then the manifest's autoscaling as BuildManifestApps gives it).
func ScaledManifestApp(app manifests.AppManifestInput, c ports.ScaleConfiguration) manifests.AppManifestInput {
	row := ScalingRow(c)
	scaled := applyScalingRow(deploycontracts.AppSpec{}, &row)
	app.Replicas = scaled.Replicas
	app.Autoscaling = nil
	if scaled.Autoscaling != nil {
		app.Autoscaling = &manifests.AutoscalingConfig{
			MinReplicas:  scaled.Autoscaling.MinReplicas,
			MaxReplicas:  scaled.Autoscaling.MaxReplicas,
			TargetCPU:    scaled.Autoscaling.TargetCPU,
			TargetMemory: scaled.Autoscaling.TargetMemory,
		}
	}
	return app
}

func int32Ptr(p *int) *int32 {
	if p == nil {
		return nil
	}
	v := int32(*p)
	return &v
}

func intPtr(p *int32) *int {
	if p == nil {
		return nil
	}
	v := int(*p)
	return &v
}
