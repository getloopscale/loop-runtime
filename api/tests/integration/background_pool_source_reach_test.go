// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"net/url"
	"os"
	"strings"
	"testing"

	loopruntimedb "github.com/getloopscale/loop-runtime/api/internal/db"
)

// The source collector and reconciler sweep source_archives,
// source_publications and source_archive_deletions over the background pool.
// A role that crosses tenants on audit_log and builds only would pass a guard
// that looks at those alone, and the source loops would then find nothing,
// silently.
func TestBackgroundPoolReach_RoleWithoutTheSourceTablesRefused(t *testing.T) {
	ctx, super := auditPool(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL", "superuser")
	const role, password = "loop_runtime_partial_worker", "partial-worker-fixture"
	exec := func(sql string) {
		t.Helper()
		if _, err := super.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	drop := func() {
		for _, sql := range []string{
			`DROP POLICY IF EXISTS audit_log_partial_worker ON audit_log`,
			`DROP POLICY IF EXISTS builds_partial_worker ON builds`,
			`DO $$ BEGIN IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_partial_worker') THEN
			   REVOKE ALL ON audit_log, builds, source_archives, source_publications, source_archive_deletions FROM loop_runtime_partial_worker;
			   DROP ROLE loop_runtime_partial_worker; END IF; END $$`,
		} {
			if _, err := super.Exec(ctx, sql); err != nil {
				t.Errorf("%s: %v", sql, err)
			}
		}
	}
	drop()
	t.Cleanup(drop)
	exec(`CREATE ROLE ` + role + ` LOGIN PASSWORD '` + password + `'`)
	exec(`GRANT SELECT, DELETE ON audit_log, builds, source_archives, source_publications, source_archive_deletions TO ` + role)
	exec(`CREATE POLICY audit_log_partial_worker ON audit_log TO ` + role + ` USING (true)`)
	exec(`CREATE POLICY builds_partial_worker ON builds TO ` + role + ` USING (true)`)

	dsn, err := url.Parse(os.Getenv("LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	if err != nil {
		t.Fatal(err)
	}
	dsn.User = url.UserPassword(role, password)
	err = loopruntimedb.AssertBackgroundPoolCrossTenant(ctx, poolFor(t, dsn.String()))

	if err == nil || !strings.Contains(err.Error(), "source_archives") {
		t.Fatalf("a pool that crosses tenants on audit_log only was accepted for the source loops: %v", err)
	}
}
