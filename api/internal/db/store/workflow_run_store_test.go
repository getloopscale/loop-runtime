// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// An output deadline too long for the database's slot count is refused before any call: the
// rounding up of the slots must not overflow and wrap into an accepted value.
func TestStartRefusesAnOutputDeadlineOfTooManySlots(t *testing.T) {
	s := &PostgresWorkflowRuns{} // no database: the request must not reach one
	_, err := s.Start(context.Background(), ports.StartWorkflowRequest{
		TenantID: "tn", EnvironmentUID: uuid.NewString(), OperationID: uuid.NewString(),
		RequestDigest: SnapshotDigest([]byte("start")), Revision: 1,
		Stages: []ports.WorkflowStage{{
			Component: "agent", ActiveDeadline: time.Minute, Snapshot: []byte("stage"),
		}},
		OutputDeadline: time.Duration(math.MaxInt64), DeadlineSlot: 3 * time.Second,
		OutputRetention: time.Hour, MaxOpenWorkflows: 1,
	})
	if !errors.Is(err, ports.ErrRunInvalidRequest) {
		t.Fatalf("an output deadline of %d slots: got %v, want %v", int64(math.MaxInt64)/int64(3*time.Second),
			err, ports.ErrRunInvalidRequest)
	}
}

// The database answers that no run matched, that two transactions deadlocked, or that a
// concurrent writer took an output key first: each maps to the error the port names for it,
// so a caller does not depend on which of two interleavings it met.
func TestWorkflowRunErrorMapsTheDatabaseOutcomesToThePortErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want error
	}{
		{"no row", pgx.ErrNoRows, ports.ErrRunNotFound},
		{"deadlock", &pgconn.PgError{Code: "40P01"}, ports.ErrRunBusy},
		{"output key taken", &pgconn.PgError{Code: "23505", ConstraintName: "workflow_run_outputs_key"}, ports.ErrRunIntegrity},
		{"environment recovering", &pgconn.PgError{Code: "LD020"}, ports.ErrRunEnvironmentRecovering},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := workflowRunError("call", c.err); !errors.Is(got, c.want) {
				t.Fatalf("workflowRunError(%v) = %v, want %v", c.err, got, c.want)
			}
		})
	}
	other := workflowRunError("call", &pgconn.PgError{Code: "23505", ConstraintName: "uq_workflow_runs_open"})
	if errors.Is(other, ports.ErrRunIntegrity) {
		t.Fatalf("another unique violation was taken for an output key conflict: %v", other)
	}
}
