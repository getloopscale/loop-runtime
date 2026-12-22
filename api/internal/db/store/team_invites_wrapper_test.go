// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/getloopscale/loop-runtime/pkg/enforcement"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// unreachableTx fails every statement, as a database that went away does.
type unreachableTx struct{}

func (unreachableTx) Exec(context.Context, string, ...interface{}) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("connection reset")
}

func (unreachableTx) Query(context.Context, string, ...interface{}) (pgx.Rows, error) {
	return nil, errors.New("connection reset")
}

func (unreachableTx) QueryRow(context.Context, string, ...interface{}) pgx.Row {
	return failedRow{}
}

type failedRow struct{}

func (failedRow) Scan(...any) error { return errors.New("connection reset") }

// Seats that cannot be counted are PLATFORM_DEGRADED (503, retry), as the plan limit
// middleware answers a count it cannot make, and the seat check is never asked.
func TestTakeSeatReportsAnUncountableTeamAsDegraded(t *testing.T) {
	asked := false
	check := func(context.Context, string, int) (enforcement.LimitResult, error) {
		asked = true
		return enforcement.LimitResult{Allowed: true}, nil
	}
	err := takeSeat(context.Background(), unreachableTx{}, "tn-a", check)
	var typed *loopruntimeerrors.LoopRuntimeError
	if !errors.As(err, &typed) || typed.Code != loopruntimeerrors.ErrPlatformDegraded.Code {
		t.Fatalf("takeSeat = %v; want PLATFORM_DEGRADED", err)
	}
	if asked {
		t.Fatal("the seat check ran without a count")
	}
}
