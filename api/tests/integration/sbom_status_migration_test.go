// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Migration 000120 gives every attestation row an SBOM status. Rows already there are never
// pending, since their images may be gone and a pending row starts a scan: a row with an
// SBOM is ready and one without failed, with a reason. A row written after it, as an older
// API writes it during a rolling update, is pending.
func TestTheSBOMStatusMigrationSettlesExistingRowsAndLeavesNewOnesPending(t *testing.T) {
	migrateBin := os.Getenv("LOOP_RUNTIME_MIGRATE_BIN")
	if migrateBin == "" {
		if auditRequired() {
			t.Fatal("LOOP_RUNTIME_MIGRATE_BIN is unset and LOOP_RUNTIME_RLS_AUDIT_REQUIRE=1 forbids skipping")
		}
		t.Skip("LOOP_RUNTIME_MIGRATE_BIN is unset (set LOOP_RUNTIME_RLS_AUDIT_REQUIRE=1 to make this a failure)")
	}
	super := dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL")
	owner := dsnOrSkip(t, "DATABASE_URL")
	roles, err := os.ReadFile("../../internal/db/testdata/test-roles.sql")
	if err != nil {
		t.Fatal(err)
	}
	const database = "sbom_status_migration"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	admin, err := pgx.Connect(ctx, super)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close(context.Background()) }()
	for _, q := range []string{"DROP DATABASE IF EXISTS " + database + " WITH (FORCE)", "CREATE DATABASE " + database} {
		if _, err := admin.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if c, err := pgx.Connect(ctx, super); err == nil {
			_, _ = c.Exec(ctx, "DROP DATABASE IF EXISTS "+database+" WITH (FORCE)")
			_ = c.Close(ctx)
		}
	})
	scoped, err := pgx.Connect(ctx, withDatabase(t, super, database))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = scoped.Close(context.Background()) }()
	if _, err := scoped.Exec(ctx, string(roles)); err != nil {
		t.Fatalf("provision the roles: %v", err)
	}
	if _, err := admin.Exec(ctx, "ALTER DATABASE "+database+" OWNER TO loop_runtime"); err != nil {
		t.Fatal(err)
	}
	migrate := func(args ...string) {
		t.Helper()
		cmd := exec.Command(migrateBin, append([]string{"-path", "../../internal/db/migrations", "-database", withDatabase(t, owner, database)}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("migrate %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	migrate("goto", "119")

	for _, q := range []string{
		`INSERT INTO users (id, email, username) VALUES ('u-sbom', 'sbom@t.io', 'u-sbom')`,
		`INSERT INTO accounts (id, display_name, owner_id) VALUES ('a-sbom', 'sbom', 'u-sbom')`,
		`INSERT INTO tenants (id, slug, owner_id, account_id, cell_id) VALUES ('tn-sbom', 'tn-sbom', 'u-sbom', 'a-sbom', 'cell-0')`,
		`INSERT INTO builds (id, tenant_id, project_id, environment, status, correlation_id, created_by, commit_sha, cell_id)
			VALUES ('b-sbom', 'tn-sbom', 'web', 'production', 'SUCCEEDED', 'corr', 'user', 'c1', 'cell-0')`,
		`INSERT INTO releases (id, build_id, tenant_id, project_id, environment, status, correlation_id, created_by, cell_id)
			VALUES ('r-sbom', 'b-sbom', 'tn-sbom', 'web', 'production', 'SUPERSEDED', 'corr', 'user', 'cell-0')`,
		`INSERT INTO release_app_attestations (id, release_id, tenant_id, app_name, image_digest, sbom_s3_key, sbom_format, sbom_component_count, cell_id)
			VALUES ('raa-with', 'r-sbom', 'tn-sbom', 'api', 'sha256:01', 'sbom/api.cdx.json', 'cyclonedx-json', 3, 'cell-0')`,
		`INSERT INTO release_app_attestations (id, release_id, tenant_id, app_name, image_digest, cell_id)
			VALUES ('raa-without', 'r-sbom', 'tn-sbom', 'web', 'sha256:02', 'cell-0')`,
	} {
		if _, err := scoped.Exec(ctx, q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
	// To this migration and back, by version: a later migration must not be the one undone.
	migrate("goto", "120")
	if _, err := scoped.Exec(ctx, `INSERT INTO release_app_attestations (id, release_id, tenant_id, app_name, image_digest, cell_id)
		VALUES ('raa-after', 'r-sbom', 'tn-sbom', 'worker', 'sha256:03', 'cell-0')`); err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"raa-with":    "ready|",
		"raa-without": "failed|no SBOM was recorded for this image",
		"raa-after":   "pending|",
	}
	for id, w := range want {
		var status string
		var failure *string
		if err := scoped.QueryRow(ctx, `SELECT sbom_status, sbom_failure FROM release_app_attestations WHERE id = $1`, id).Scan(&status, &failure); err != nil {
			t.Fatal(err)
		}
		got := status + "|"
		if failure != nil {
			got += *failure
		}
		if got != w {
			t.Errorf("%s = %q after the migration, want %q", id, got, w)
		}
	}
	// A ready row without its SBOM, or a failed one without a reason, is refused.
	for _, q := range []string{
		`UPDATE release_app_attestations SET sbom_status = 'ready' WHERE id = 'raa-after'`,
		`UPDATE release_app_attestations SET sbom_status = 'failed' WHERE id = 'raa-after'`,
		`UPDATE release_app_attestations SET sbom_status = 'scanning' WHERE id = 'raa-after'`,
	} {
		if _, err := scoped.Exec(ctx, q); err == nil {
			t.Errorf("%s was accepted", q)
		}
	}
	migrate("goto", "119")
	var columns int
	if err := scoped.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'release_app_attestations' AND column_name LIKE 'sbom_%' AND column_name IN ('sbom_status', 'sbom_failure', 'sbom_attempts')`).Scan(&columns); err != nil {
		t.Fatal(err)
	}
	if columns != 0 {
		t.Errorf("%d SBOM status columns left after the down migration", columns)
	}
}
