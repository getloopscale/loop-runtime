// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package placement

import "context"

// UnplacedCellID is the cell of every tenant of an install without a delivery plane
// (LOOP_RUNTIME_DELIVERY_PLANE=none, #1912). No cell carries it: no cells row, no
// ClusterCredential. Once the install has a cell, the admin cell pin (CellPinner) moves each
// tenant to it.
const UnplacedCellID = "cell-unplaced"

// UnplacedEngine places tenants in an install with no cell. Signing up still creates a team,
// and tenants.cell_id is required (#980), so the engine records each tenant on
// UnplacedCellID. The write runs under the placement lock as with cells, so a tenant and an
// admin cell pin never interleave.
type UnplacedEngine struct {
	serialize Serializer // nil runs the write without the lock (tests only)
}

// NewUnplacedEngine returns the engine. serialize is the placement lock
// (NewAdvisoryLockSerializer); nil runs without it.
func NewUnplacedEngine(serialize Serializer) *UnplacedEngine {
	return &UnplacedEngine{serialize: serialize}
}

// AssignCell returns UnplacedCellID.
func (e *UnplacedEngine) AssignCell(context.Context) (string, error) {
	return UnplacedCellID, nil
}

// AssignAndExecute runs fn with UnplacedCellID under the placement lock and returns its error.
func (e *UnplacedEngine) AssignAndExecute(ctx context.Context, fn func(ctx context.Context, cellID string) error) error {
	run := func(ctx context.Context) error { return fn(ctx, UnplacedCellID) }
	if e.serialize == nil {
		return run(ctx)
	}
	return e.serialize(ctx, run)
}
