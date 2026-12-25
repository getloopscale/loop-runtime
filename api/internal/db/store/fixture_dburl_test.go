// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/servicetest"
)

// fixtureDBURL is where the store's database tests seed and run. Their fixtures write
// rows of arbitrary tenants with no tenant scope, which under fail-closed RLS only the
// cross-tenant worker role admits: the owner lost its maintenance policies in 000064
// (#387).
func fixtureDBURL(t testing.TB) string {
	t.Helper()
	return servicetest.Address(t, servicetest.Postgres, "LOOP_RUNTIME_WORKER_DATABASE_URL")
}
