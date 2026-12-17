// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/pgparametergrant"
)

func runGrant(args []string) int { return 1 }

func runGrantParameterOn(ctx context.Context, cluster pgparametergrant.Cluster, args []string) int {
	return 1
}
