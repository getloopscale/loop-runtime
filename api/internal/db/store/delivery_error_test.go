// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// An error the database returns every time for the same arguments is a malformed request,
// so the cell's agent does not send it forever; a failure that can pass is not.
func TestDeliveryErrorMarksWhatTheDatabaseRefusesForGood(t *testing.T) {
	for code, forGood := range map[string]bool{
		"22021": true,  // character not in repertoire: a NUL in text
		"22P02": true,  // invalid text representation
		"22003": true,  // numeric value out of range
		"23514": true,  // check violation
		"54000": false, // program limit exceeded: also the wraparound guard, which passes later
		"LD006": true,  // the functions' refusal of a malformed argument
		"40001": false, // serialization failure
		"40P01": false, // deadlock
		"08006": false, // connection failure
		"23505": false, // unique violation
		"57014": false, // query canceled
		"LD001": false, // a domain error of its own
	} {
		err := deliveryError("act", fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: code, Message: "m"}))
		if got := errors.Is(err, ports.ErrDeliveryInvalidRequest); got != forGood {
			t.Errorf("SQLSTATE %s: malformed = %v, want %v (%v)", code, got, forGood, err)
		}
	}
	if err := deliveryError("act", errors.New("pool closed")); errors.Is(err, ports.ErrDeliveryInvalidRequest) {
		t.Errorf("an error without a SQLSTATE is malformed: %v", err)
	}
}

// An environment that left Serving after a database restore (LD020, migration 000104)
// reaches the caller as ErrDeliveryEnvironmentRecovering, not as a malformed request:
// the same call succeeds once the recovery ends.
func TestDeliveryErrorNamesARecoveringEnvironment(t *testing.T) {
	err := deliveryError("record", fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "LD020", Message: "m"}))
	if !errors.Is(err, ports.ErrDeliveryEnvironmentRecovering) {
		t.Errorf("LD020 = %v, want ErrDeliveryEnvironmentRecovering", err)
	}
	if errors.Is(err, ports.ErrDeliveryInvalidRequest) {
		t.Errorf("LD020 counted as malformed: %v", err)
	}
}

// Migration 000113's refusal of a terminal transition outside READ COMMITTED (LD035) is not
// a revision without an apply command (LD039): a caller that took one for the other would
// report a missing command for a transaction it should run again.
func TestDeliveryErrorKeepsTheIsolationRefusalApartFromAMissingApplyCommand(t *testing.T) {
	isolation := deliveryError("finish", fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "LD035", Message: "m"}))
	if errors.Is(isolation, ports.ErrDeliveryNoApplyCommand) {
		t.Errorf("LD035 = %v, taken for a missing apply command", isolation)
	}
	missing := deliveryError("fail", fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "LD039", Message: "m"}))
	if !errors.Is(missing, ports.ErrDeliveryNoApplyCommand) {
		t.Errorf("LD039 = %v, want ErrDeliveryNoApplyCommand", missing)
	}
}
