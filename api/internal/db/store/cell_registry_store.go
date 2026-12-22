// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/getloopscale/loop-runtime/api/internal/cellgateway"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
)

// PostgresCellRegistry reads the cells table for the cell gateway. The table is not
// tenant-owned; the gateway reads it on the worker pool.
type PostgresCellRegistry struct {
	DB db.DBTX
}

var _ cellgateway.CellRegistry = (*PostgresCellRegistry)(nil)

// CellStatus is the cell's status; cellgateway.ErrCellNotServed when no row names it.
func (r *PostgresCellRegistry) CellStatus(ctx context.Context, cellID string) (string, error) {
	row, err := generated.New().LookupCellForPin(ctx, db.Generated(r.DB), cellID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("cell registry: %s: %w", cellID, cellgateway.ErrCellNotServed)
	}
	if err != nil {
		return "", fmt.Errorf("cell registry: read cell %s: %w", cellID, err)
	}
	return row.Status, nil
}
