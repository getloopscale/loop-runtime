// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"

	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// build_wrapper_ifcurrent_test.go — M9 5b T-B: UpdateStatusIfCurrent
// (ADR 2026-07-03-m9-5b-nil-tx-status-atomicity).
//
// Two layers, matching the established build/release store test convention:
//   (1) Hermetic: the SafeTransition guard runs in Go BEFORE any DB roundtrip,
//       so an invalid transition returns the typed error with a nil pool — no
//       DB touched. This locks MA-7 (SafeTransition stays in Go).
//   (2) Real PG: the CAS 0-rows-superseded / applies-when-match behavior is
//       single-statement SQL, run against the database of ci.yml's tenant-isolation job.

// (1) HERMETIC — invalid transition returns NewInvalidTransition before the DB.
func TestBuildUpdateStatusIfCurrent_InvalidTransitionRejected_Hermetic(t *testing.T) {
	// nil pool is safe: the SafeTransition guard returns before s.gen(nil).
	s := NewBuildStoreSqlc(nil)

	// SUCCEEDED is terminal — BuildStarted is not a valid event from it.
	_, err := s.UpdateStatusIfCurrent(
		context.Background(),
		"bld-x", "tn-x",
		statemachine.BPhSucceeded,
		string(statemachine.BPEventStarted),
	)
	if err == nil {
		t.Fatal("invalid transition (SUCCEEDED + BuildStarted) must return an error, no DB call")
	}
	var te *loopruntimeerrors.LoopRuntimeError
	if !errors.As(err, &te) || te.Code != "INVALID_TRANSITION" {
		t.Errorf("want typed INVALID_TRANSITION, got %v", err)
	}
}

// (1b) HERMETIC — an unsupported target (RELEASING/CANCELLING is not a lock-free
// CAS caller) is rejected loudly, still before any DB roundtrip.
func TestBuildUpdateStatusIfCurrent_UnsupportedTargetRejected_Hermetic(t *testing.T) {
	s := NewBuildStoreSqlc(nil)
	// RUNNING + BuildSucceeded → RELEASING, which is NOT a supported CAS target
	// (only RUNNING + terminal SUCCEEDED/FAILED/CANCELLED). Must error at the
	// default switch arm, before s.gen(nil) — no panic.
	_, err := s.UpdateStatusIfCurrent(
		context.Background(),
		"bld-x", "tn-x",
		statemachine.BPhRunning,
		string(statemachine.BPEventSucceeded),
	)
	if err == nil {
		t.Fatal("unsupported CAS target (RELEASING) must return an error before the DB")
	}
}

// T-E — the read-modify-write UpdateStatus REJECTS a nil tx (build + release),
// hermetic: the guard returns before any DB roundtrip (nil pool safe).
func TestBuildUpdateStatus_RejectsNilTx_Hermetic(t *testing.T) {
	s := NewBuildStoreSqlc(nil)
	_, err := s.UpdateStatus(context.Background(), nil, "bld-x", string(statemachine.BPEventStarted))
	if !errors.Is(err, db.ErrNilTxStatusMutation) {
		t.Errorf("UpdateStatus(nil tx) must return ErrNilTxStatusMutation, got %v", err)
	}
}

func TestReleaseUpdateStatus_RejectsNilTx_Hermetic(t *testing.T) {
	s := NewReleaseStoreSqlc(nil)
	_, err := s.UpdateStatus(context.Background(), nil, "rel-x", "SyncCompleted")
	if !errors.Is(err, db.ErrNilTxStatusMutation) {
		t.Errorf("UpdateStatus(nil tx) must return ErrNilTxStatusMutation, got %v", err)
	}
}

// (2) REAL PG: the CAS applies while the row is in the expected status and is a no-op once
// it has left it, the case of a second watcher racing the first. On the worker role, as the
// build loops run (servicetest, LOOP_RUNTIME_E2E_DATABASE_URL).
func TestBuildUpdateStatusIfCurrent_AppliesOnlyWhileTheRowIsInTheExpectedStatus(t *testing.T) {
	ctx, pool := meteringPool(t)
	const tenantID = "tn-build-cas"
	buildID := fmt.Sprintf("bld-cas-%d", time.Now().UnixNano())
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM builds WHERE id = $1`, buildID) })
	if _, err := pool.Exec(ctx, `INSERT INTO builds (id, tenant_id, project_id, environment, status, correlation_id, created_by, commit_sha, cell_id)
		VALUES ($1, $2, 'web-shop', 'production', 'QUEUED', 'corr', 'user', 'c1', 'cell-0')`, buildID, tenantID); err != nil {
		t.Fatalf("seed build: %v", err)
	}
	s := NewBuildStoreSqlc(&db.PgxAdapter{Pool: pool})

	got, err := s.UpdateStatusIfCurrent(ctx, buildID, tenantID, statemachine.BPhQueued, string(statemachine.BPEventStarted))
	if err != nil {
		t.Fatalf("first UpdateStatusIfCurrent: %v", err)
	}
	if got == nil || got.Status != string(statemachine.BPhRunning) {
		t.Fatalf("first UpdateStatusIfCurrent = %+v, want the build RUNNING", got)
	}

	// The row is RUNNING now: a caller that still believes it QUEUED changes nothing.
	again, err := s.UpdateStatusIfCurrent(ctx, buildID, tenantID, statemachine.BPhQueued, string(statemachine.BPEventStarted))
	if err != nil || again != nil {
		t.Fatalf("stale UpdateStatusIfCurrent = %+v, %v, want nil, nil (superseded no-op)", again, err)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM builds WHERE id = $1`, buildID).Scan(&status); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if status != string(statemachine.BPhRunning) {
		t.Errorf("status = %s after the stale call, want RUNNING", status)
	}
}
