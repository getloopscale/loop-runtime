// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"errors"

	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// Retired fails: the cell operator runs no retirer yet, so its agent never confirms one, and a
// confirmation reaching this double is a bug.
func (g *commandGateway) Retired(context.Context, string, cellapi.Retirement) error {
	return errors.New("the cell operator's agent confirmed a retirement, and it runs no retirer")
}

// Retired fails for the same reason.
func (g *electionGateway) Retired(context.Context, string, cellapi.Retirement) error {
	return errors.New("the cell operator's agent confirmed a retirement, and it runs no retirer")
}
