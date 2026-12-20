// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package placementadapter

import (
	"context"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
)

// EnvironmentDemandAdapter implements placement.EnvironmentDemandStore over
// the cell store's environment_demands rows (#1027).
type EnvironmentDemandAdapter struct {
	Store *store.PostgresCellStore
}

var _ placement.EnvironmentDemandStore = (*EnvironmentDemandAdapter)(nil)

// EnvironmentDemand implements placement.EnvironmentDemandStore.
func (a *EnvironmentDemandAdapter) EnvironmentDemand(ctx context.Context, tenantID, projectID, environment string) (placement.EnvironmentDemand, bool, error) {
	row, found, err := a.Store.EnvironmentDemand(ctx, tenantID, projectID, environment)
	if err != nil || !found {
		return placement.EnvironmentDemand{}, found, err
	}
	return placement.EnvironmentDemand{
		CellID:     row.CellID,
		Demand:     placement.Demand{CPUMillis: row.CPUMillis, MemoryBytes: row.MemoryBytes},
		Reserved:   placement.Demand{CPUMillis: row.ReservedCPUMillis, MemoryBytes: row.ReservedMemoryBytes},
		AdmittedAt: row.AdmittedAt,
	}, true, nil
}

// SaveEnvironmentDemand implements placement.EnvironmentDemandStore.
func (a *EnvironmentDemandAdapter) SaveEnvironmentDemand(ctx context.Context, tenantID, projectID, environment string, d placement.EnvironmentDemand) error {
	return a.Store.SaveEnvironmentDemand(ctx, tenantID, projectID, environment, store.EnvironmentDemandRow{
		CellID:              d.CellID,
		CPUMillis:           d.Demand.CPUMillis,
		MemoryBytes:         d.Demand.MemoryBytes,
		ReservedCPUMillis:   d.Reserved.CPUMillis,
		ReservedMemoryBytes: d.Reserved.MemoryBytes,
		AdmittedAt:          d.AdmittedAt,
	})
}

// ReservedSince implements placement.EnvironmentDemandStore.
func (a *EnvironmentDemandAdapter) ReservedSince(ctx context.Context, cellID string, since time.Time) (placement.Demand, error) {
	cpu, memory, err := a.Store.ReservedSince(ctx, cellID, since)
	return placement.Demand{CPUMillis: cpu, MemoryBytes: memory}, err
}
