// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package placement

import (
	"context"
	"errors"
	"regexp"
	"testing"
)

// An install without a delivery plane (LOOP_RUNTIME_DELIVERY_PLANE=none, #1912) has no cell,
// yet signing up still creates a team. Its tenants are recorded on UnplacedCellID, a cell id no
// cell carries, under the same placement lock, and the admin cell pin moves them to a real
// cell once the install has one.

func TestUnplacedEngine_RecordsEveryTenantOnTheUnplacedCellUnderTheLock(t *testing.T) {
	locked := false
	serialize := func(ctx context.Context, fn func(ctx context.Context) error) error {
		locked = true
		defer func() { locked = false }()
		return fn(ctx)
	}
	engine := NewUnplacedEngine(serialize)

	var got string
	err := engine.AssignAndExecute(context.Background(), func(_ context.Context, cellID string) error {
		if !locked {
			t.Error("the tenant was written outside the placement lock")
		}
		got = cellID
		return nil
	})

	if err != nil || got != UnplacedCellID {
		t.Fatalf("AssignAndExecute = %v with cell %q, want nil with %q", err, got, UnplacedCellID)
	}
}

func TestUnplacedEngine_ReturnsTheWriteError(t *testing.T) {
	want := errors.New("tenant insert refused")
	engine := NewUnplacedEngine(nil)

	err := engine.AssignAndExecute(context.Background(), func(context.Context, string) error { return want })

	if !errors.Is(err, want) {
		t.Errorf("AssignAndExecute = %v, want %v", err, want)
	}
}

func TestUnplacedEngine_AssignCellIsTheUnplacedCell(t *testing.T) {
	got, err := NewUnplacedEngine(nil).AssignCell(context.Background())

	if err != nil || got != UnplacedCellID {
		t.Errorf("AssignCell = %q, %v; want %q, nil", got, err, UnplacedCellID)
	}
}

// The Tenant CR and the cells table accept a cell id of this shape only.
func TestUnplacedCellID_IsAValidCellID(t *testing.T) {
	if !regexp.MustCompile(`^cell-[a-z0-9-]+$`).MatchString(UnplacedCellID) {
		t.Errorf("UnplacedCellID = %q does not match ^cell-[a-z0-9-]+$", UnplacedCellID)
	}
}
