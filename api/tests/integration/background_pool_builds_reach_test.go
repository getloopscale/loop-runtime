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

// The source collector keeps an archive while a build names it, by a NOT EXISTS
// over builds. A worker that cannot see some builds would find an archive in use
// unreferenced and collect it, so the background pool must prove it sees every
// build, as it proves it for the tables it sweeps.
func TestBackgroundPoolReach_RoleThatCannotSeeEveryBuildRefused(t *testing.T) {
	const role, password = "loop_runtime_builds_blind_worker", "builds-blind-fixture"
	const group = "loop_runtime_builds_blind_group"
	swept := "audit_log, builds, source_archives, source_publications, source_archive_deletions, tenants, subscriptions, delivery_environments, delivery_operations, delivery_activation_effects"
	for name, tc := range map[string]struct {
		setup []string
		want  string
	}{
		"no policy on builds": {
			want: "builds",
		},
		"a policy on builds for inserts only": {
			setup: []string{`CREATE POLICY builds_blind_worker ON builds FOR INSERT TO ` + role + ` WITH CHECK (true)`},
			want:  "builds",
		},
		"a restrictive policy that hides builds": {
			setup: []string{
				`CREATE POLICY builds_blind_worker ON builds TO ` + role + ` USING (true) WITH CHECK (true)`,
				`CREATE POLICY builds_blind_worker_hide ON builds AS RESTRICTIVE TO ` + role + ` USING (status <> 'FAILED')`,
			},
			want: "builds",
		},
		"a restrictive policy inherited from a group role that hides builds": {
			setup: []string{
				`CREATE POLICY builds_blind_worker ON builds TO ` + role + ` USING (true) WITH CHECK (true)`,
				`CREATE ROLE ` + group + ` NOLOGIN`,
				`GRANT ` + group + ` TO ` + role,
				`CREATE POLICY builds_blind_worker_hide ON builds AS RESTRICTIVE TO ` + group + ` USING (status <> 'FAILED')`,
			},
			want: "builds",
		},
		// PostgreSQL applies a policy to the members of its role that inherit its
		// privileges, as pg_has_role(..., 'USAGE') says: a membership without
		// inheritance leaves the policy out, and the worker sees every build.
		"a restrictive policy of a group role it belongs to without inheriting": {
			setup: []string{
				`CREATE POLICY builds_blind_worker ON builds TO ` + role + ` USING (true) WITH CHECK (true)`,
				`CREATE ROLE ` + group + ` NOLOGIN`,
				`GRANT ` + group + ` TO ` + role + ` WITH INHERIT FALSE`,
				`CREATE POLICY builds_blind_worker_hide ON builds AS RESTRICTIVE TO ` + group + ` USING (status <> 'FAILED')`,
			},
			want: "",
		},
		"no right to queue the removal of an object": {
			setup: []string{
				`CREATE POLICY builds_blind_worker ON builds TO ` + role + ` USING (true) WITH CHECK (true)`,
				`REVOKE INSERT ON source_archive_deletions FROM ` + role,
			},
			want: "INSERT on source_archive_deletions",
		},
		"no right to record a failed removal": {
			setup: []string{
				`CREATE POLICY builds_blind_worker ON builds TO ` + role + ` USING (true) WITH CHECK (true)`,
				`REVOKE UPDATE ON source_archive_deletions FROM ` + role,
			},
			want: "UPDATE on source_archive_deletions",
		},
		"a policy on the queue that refuses the rows it would write": {
			setup: []string{
				`CREATE POLICY builds_blind_worker ON builds TO ` + role + ` USING (true) WITH CHECK (true)`,
				`DROP POLICY source_archive_deletions_blind_worker ON source_archive_deletions`,
				`CREATE POLICY source_archive_deletions_blind_worker ON source_archive_deletions TO ` + role + ` USING (true) WITH CHECK (false)`,
			},
			want: "source_archive_deletions",
		},
		"no policy on tenants": {
			setup: []string{
				`CREATE POLICY builds_blind_worker ON builds TO ` + role + ` USING (true) WITH CHECK (true)`,
				`DROP POLICY tenants_blind_worker ON tenants`,
			},
			want: "tenants",
		},
		"no right to lock a tenant": {
			setup: []string{
				`CREATE POLICY builds_blind_worker ON builds TO ` + role + ` USING (true) WITH CHECK (true)`,
				`REVOKE UPDATE ON tenants FROM ` + role,
			},
			want: "UPDATE on tenants",
		},
		// The plan and standing readers run on this pool: a worker that cannot see a
		// subscription reads its Account as one without a subscription, in good standing on
		// the free plan, and a suspended Account would deploy (#1388).
		"no policy on subscriptions": {
			setup: []string{
				`CREATE POLICY builds_blind_worker ON builds TO ` + role + ` USING (true) WITH CHECK (true)`,
				`DROP POLICY subscriptions_blind_worker ON subscriptions`,
			},
			want: "subscriptions",
		},
		"no right to read subscriptions": {
			setup: []string{
				`CREATE POLICY builds_blind_worker ON builds TO ` + role + ` USING (true) WITH CHECK (true)`,
				`REVOKE SELECT ON subscriptions FROM ` + role,
			},
			want: "SELECT on subscriptions",
		},
		// The delivery decision worker lists the environments with an operation in flight:
		// one it cannot see is never decided, with no error.
		"no policy on delivery_environments": {
			setup: []string{
				`CREATE POLICY builds_blind_worker ON builds TO ` + role + ` USING (true) WITH CHECK (true)`,
				`DROP POLICY delivery_environments_blind_worker ON delivery_environments`,
			},
			want: "delivery_environments",
		},
		"no right to read delivery_operations": {
			setup: []string{
				`CREATE POLICY builds_blind_worker ON builds TO ` + role + ` USING (true) WITH CHECK (true)`,
				`REVOKE SELECT ON delivery_operations FROM ` + role,
			},
			want: "SELECT on delivery_operations",
		},
		// The activation effects consumer takes and deletes the activations of every tenant:
		// one it cannot see would never be counted nor reported, with no error.
		"no policy on delivery_activation_effects": {
			setup: []string{
				`CREATE POLICY builds_blind_worker ON builds TO ` + role + ` USING (true) WITH CHECK (true)`,
				`DROP POLICY delivery_activation_effects_blind_worker ON delivery_activation_effects`,
			},
			want: "delivery_activation_effects",
		},
		"no right to delete delivery_activation_effects": {
			setup: []string{
				`CREATE POLICY builds_blind_worker ON builds TO ` + role + ` USING (true) WITH CHECK (true)`,
				`REVOKE DELETE ON delivery_activation_effects FROM ` + role,
			},
			want: "DELETE on delivery_activation_effects",
		},
		"no right to delete the archives it collects": {
			setup: []string{
				`CREATE POLICY builds_blind_worker ON builds TO ` + role + ` USING (true) WITH CHECK (true)`,
				`REVOKE DELETE ON source_archives FROM ` + role,
			},
			want: "source_archives",
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, super := auditPool(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL", "superuser")
			exec := func(sql string) {
				t.Helper()
				if _, err := super.Exec(ctx, sql); err != nil {
					t.Fatalf("%s: %v", sql, err)
				}
			}
			drop := func() {
				for _, sql := range []string{
					`DROP POLICY IF EXISTS builds_blind_worker ON builds`,
					`DROP POLICY IF EXISTS builds_blind_worker_hide ON builds`,
					`DROP POLICY IF EXISTS audit_log_blind_worker ON audit_log`,
					`DROP POLICY IF EXISTS source_archives_blind_worker ON source_archives`,
					`DROP POLICY IF EXISTS source_publications_blind_worker ON source_publications`,
					`DROP POLICY IF EXISTS source_archive_deletions_blind_worker ON source_archive_deletions`,
					`DROP POLICY IF EXISTS tenants_blind_worker ON tenants`,
					`DROP POLICY IF EXISTS subscriptions_blind_worker ON subscriptions`,
					`DROP POLICY IF EXISTS delivery_environments_blind_worker ON delivery_environments`,
					`DROP POLICY IF EXISTS delivery_operations_blind_worker ON delivery_operations`,
					`DROP POLICY IF EXISTS delivery_activation_effects_blind_worker ON delivery_activation_effects`,
					`DO $$ BEGIN IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '` + role + `') THEN
					   REVOKE ALL ON ` + swept + ` FROM ` + role + `;
					   DROP ROLE ` + role + `; END IF;
					   IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '` + group + `') THEN DROP ROLE ` + group + `; END IF; END $$`,
				} {
					if _, err := super.Exec(ctx, sql); err != nil {
						t.Errorf("%s: %v", sql, err)
					}
				}
			}
			drop()
			t.Cleanup(drop)
			exec(`CREATE ROLE ` + role + ` LOGIN PASSWORD '` + password + `'`)
			exec(`GRANT SELECT, INSERT, UPDATE, DELETE ON ` + swept + ` TO ` + role)
			for _, table := range []string{"audit_log", "source_archives", "source_publications", "source_archive_deletions", "tenants", "subscriptions", "delivery_environments", "delivery_operations", "delivery_activation_effects"} {
				exec(`CREATE POLICY ` + table + `_blind_worker ON ` + table + ` TO ` + role + ` USING (true) WITH CHECK (true)`)
			}
			for _, sql := range tc.setup {
				exec(sql)
			}

			dsn, err := url.Parse(os.Getenv("LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
			if err != nil {
				t.Fatal(err)
			}
			dsn.User = url.UserPassword(role, password)
			err = loopruntimedb.AssertBackgroundPoolCrossTenant(ctx, poolFor(t, dsn.String()))

			if tc.want == "" {
				if err != nil {
					t.Fatalf("the background pool was refused with %s: %v", name, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("the background pool was accepted with %s: %v", name, err)
			}
		})
	}
}

// The worker role the migrations create passes: it sees every build and may
// change the source tables as the loops do.
func TestBackgroundPoolReach_TheWorkerRolePasses(t *testing.T) {
	ctx, pool := auditPool(t, "LOOP_RUNTIME_WORKER_DATABASE_URL", "worker")
	if err := loopruntimedb.AssertBackgroundPoolCrossTenant(ctx, pool); err != nil {
		t.Fatalf("the worker role was refused: %v", err)
	}
}
