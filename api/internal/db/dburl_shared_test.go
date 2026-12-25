// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package db

import (
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/servicetest"
)

// secretL19DBURL returns the owner's connection string for the root db tests
// (releases_active_unique_test, loop_runtime_worker_role_test): DATABASE_URL, which ci.yml's
// tenant-isolation job sets to the loop_runtime owner.
func secretL19DBURL(t testing.TB) string {
	t.Helper()
	return servicetest.Address(t, servicetest.Postgres, "DATABASE_URL")
}
