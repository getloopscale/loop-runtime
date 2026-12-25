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
