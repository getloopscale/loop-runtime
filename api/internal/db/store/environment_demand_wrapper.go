// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
)

// EnvironmentDemandRow is an environment's admitted demand (#1027), in the
// shape of environment_demands. placementadapter turns it into
// placement.EnvironmentDemand; the two are separate to keep db free of the
// placement import.
type EnvironmentDemandRow struct {
	CellID              string
	CPUMillis           int64
	MemoryBytes         int64
	ReservedCPUMillis   int64
	ReservedMemoryBytes int64
	AdmittedAt          time.Time
}

// EnvironmentDemand returns the demand last admitted for an environment's
// pods (#1027), and false when none was.
func (s *PostgresCellStore) EnvironmentDemand(ctx context.Context, tenantID, projectID, environment string) (EnvironmentDemandRow, bool, error) {
	row, err := generated.New().GetEnvironmentDemand(ctx, s.bridge(), generated.GetEnvironmentDemandParams{
		TenantID: tenantID, ProjectID: projectID, Environment: environment,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return EnvironmentDemandRow{}, false, nil
	}
	if err != nil {
		return EnvironmentDemandRow{}, false, fmt.Errorf("cell store: read admitted demand of %s/%s/%s: %w", tenantID, projectID, environment, err)
	}
	return EnvironmentDemandRow{
		CellID:              row.CellID,
		CPUMillis:           row.CpuMillis,
		MemoryBytes:         row.MemoryBytes,
		ReservedCPUMillis:   row.ReservedCpuMillis,
		ReservedMemoryBytes: row.ReservedMemoryBytes,
		AdmittedAt:          row.AdmittedAt.Time,
	}, true, nil
}

// SaveEnvironmentDemand records the demand admitted for an environment's pods.
func (s *PostgresCellStore) SaveEnvironmentDemand(ctx context.Context, tenantID, projectID, environment string, d EnvironmentDemandRow) error {
	err := generated.New().UpsertEnvironmentDemand(ctx, s.bridge(), generated.UpsertEnvironmentDemandParams{
		TenantID:            tenantID,
		ProjectID:           projectID,
		Environment:         environment,
		CellID:              d.CellID,
		CpuMillis:           d.CPUMillis,
		MemoryBytes:         d.MemoryBytes,
		ReservedCpuMillis:   d.ReservedCPUMillis,
		ReservedMemoryBytes: d.ReservedMemoryBytes,
		AdmittedAt:          pgtype.Timestamptz{Time: d.AdmittedAt, Valid: true},
	})
	if err != nil {
		return fmt.Errorf("cell store: record admitted demand of %s/%s/%s: %w", tenantID, projectID, environment, err)
	}
	return nil
}

// ReservedSince sums what the environments of a cell admitted after since
// still reserve there.
func (s *PostgresCellStore) ReservedSince(ctx context.Context, cellID string, since time.Time) (cpuMillis, memoryBytes int64, err error) {
	row, err := generated.New().SumCellReservationsSince(ctx, s.bridge(), generated.SumCellReservationsSinceParams{
		CellID:     cellID,
		AdmittedAt: pgtype.Timestamptz{Time: since, Valid: true},
	})
	if err != nil {
		return 0, 0, fmt.Errorf("cell store: sum reservations of %s since %s: %w", cellID, since.Format(time.RFC3339), err)
	}
	return row.CpuMillis, row.MemoryBytes, nil
}

// PostgresEnvironmentDemandCleaner deletes the environment_demands row of a
// deleted environment, in the transaction of its environment lock when given
// one (projects.ProjectDeleteDemands, #1027).
type PostgresEnvironmentDemandCleaner struct {
	DB db.DBTX
}

// DeleteEnvironmentDemand forgets what the environment admitted. A missing row
// is a no-op, so a retried delete passes.
func (c *PostgresEnvironmentDemandCleaner) DeleteEnvironmentDemand(ctx context.Context, tx db.DBTX, tenantID, projectID, environment string) error {
	target := c.DB
	if tx != nil {
		target = tx
	}
	if err := generated.New().DeleteEnvironmentDemand(ctx, db.Generated(target), generated.DeleteEnvironmentDemandParams{
		TenantID: tenantID, ProjectID: projectID, Environment: environment,
	}); err != nil {
		return fmt.Errorf("environment demand store: delete %s/%s/%s: %w", tenantID, projectID, environment, err)
	}
	return nil
}
