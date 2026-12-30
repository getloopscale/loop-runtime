// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/servicetest"
)

// sbomRow is one release row of an image, seeded with its build and release.
type sbomRow struct {
	tenant, ref, app, digest string
	status                   string // pending, ready or failed
	attempts                 int
}

// seedSBOMRows writes the tenants, projects, builds, releases and attestation rows of rows
// through q, each row in a build and a release of its own, and returns the rows' ids.
func seedSBOMRows(t *testing.T, ctx context.Context, q interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, prefix string, rows []sbomRow) []string {
	t.Helper()
	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := q.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed %q: %v", sql, err)
		}
	}
	user, account := prefix+"-u", prefix+"-a"
	mustExec(`INSERT INTO users (id, email, username) VALUES ($1, $2, $1)`, user, user+"@t.io")
	mustExec(`INSERT INTO accounts (id, display_name, owner_id) VALUES ($1, $1, $2)`, account, user)
	tenants, projects := map[string]bool{}, map[string]bool{}
	ids := make([]string, 0, len(rows))
	for i, r := range rows {
		if !tenants[r.tenant] {
			mustExec(`INSERT INTO tenants (id, slug, owner_id, account_id, cell_id) VALUES ($1, $1, $2, $3, 'cell-0')`, r.tenant, user, account)
			tenants[r.tenant] = true
		}
		var ref *string
		if r.ref != "" {
			if !projects[r.ref] {
				mustExec(`INSERT INTO projects (id, tenant_id, name, created_by) VALUES ($1, $2, $1, $3)`, r.ref, r.tenant, user)
				projects[r.ref] = true
			}
			ref = &r.ref
		}
		build, release, id := fmt.Sprintf("%s-b%d", prefix, i), fmt.Sprintf("%s-r%d", prefix, i), fmt.Sprintf("raa-%s-%d", prefix, i)
		mustExec(`INSERT INTO builds (id, tenant_id, project_id, environment, status, correlation_id, created_by, commit_sha, cell_id, project_ref)
			VALUES ($1, $2, 'web', 'production', 'SUCCEEDED', 'corr', 'user', 'c1', 'cell-0', $3)`, build, r.tenant, ref)
		mustExec(`INSERT INTO releases (id, build_id, tenant_id, project_id, environment, status, correlation_id, created_by, cell_id)
			VALUES ($1, $2, $3, 'web', 'production', 'SUPERSEDED', 'corr', 'user', 'cell-0')`, release, build, r.tenant)
		var key, format, failure *string
		var count *int
		switch r.status {
		case "ready":
			k, f, c := "sbom/"+id+".cdx.json", "cyclonedx-json", 7
			key, format, count = &k, &f, &c
		case "failed":
			f := "the scan failed"
			failure = &f
		}
		mustExec(`INSERT INTO release_app_attestations (id, release_id, tenant_id, app_name, image_digest, sbom_s3_key, sbom_format, sbom_component_count, sbom_status, sbom_failure, sbom_attempts, cell_id, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, 'cell-0', $12)`,
			id, release, r.tenant, r.app, r.digest, key, format, count, r.status, failure, r.attempts, time.Date(2026, 12, 29, 9, i, 0, 0, time.UTC))
		ids = append(ids, id)
	}
	return ids
}

// sbomTx opens a transaction on the worker database that the test rolls back.
func sbomTx(t *testing.T) (context.Context, pgx.Tx) {
	t.Helper()
	dsn := servicetest.Address(t, servicetest.Postgres, "LOOP_RUNTIME_E2E_DATABASE_URL")
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return ctx, tx
}

func sbomStatuses(t *testing.T, ctx context.Context, tx pgx.Tx, ids []string) []string {
	t.Helper()
	out := make([]string, len(ids))
	for i, id := range ids {
		var status string
		var attempts int
		var key *string
		if err := tx.QueryRow(ctx, `SELECT sbom_status, sbom_attempts, sbom_s3_key FROM release_app_attestations WHERE id = $1`, id).Scan(&status, &attempts, &key); err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		out[i] = fmt.Sprintf("%s/%d", status, attempts)
		if key != nil {
			out[i] += "/" + *key
		}
	}
	return out
}

const (
	sbomDigestA = "sha256:aaaa"
	sbomDigestB = "sha256:bbbb"
)

// The pending list names each image once, with the most attempts of its pending rows, and
// leaves out images with no pending row. A build that names no project row is listed with
// an empty project ref, so the reconciler can fail it.
func TestSBOMImageStoreListsEachPendingImageOnce(t *testing.T) {
	ctx, tx := sbomTx(t)
	seedSBOMRows(t, ctx, tx, "sbom-list", []sbomRow{
		{"tn-sbom-list", "proj-sbom-list", "api", sbomDigestA, "pending", 1},
		{"tn-sbom-list", "proj-sbom-list", "api", sbomDigestA, "pending", 2}, // a release that reused the image
		{"tn-sbom-list", "proj-sbom-list", "api", sbomDigestA, "ready", 0},
		{"tn-sbom-list", "proj-sbom-list", "web", sbomDigestB, "failed", 0},
		{"tn-sbom-list", "", "api", sbomDigestB, "pending", 0},
	})
	images, err := NewSBOMImageStore(&db.PgxTxAdapter{Tx: tx}).PendingImages(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	mine := map[string]SBOMImage{}
	for _, img := range images {
		if img.TenantID == "tn-sbom-list" {
			mine[img.ProjectRef+"/"+img.AppName+"/"+img.Digest] = img
		}
	}
	want := map[string]SBOMImage{
		// Each image's oldest pending row was written at 09:0i, i its seed index.
		"proj-sbom-list/api/" + sbomDigestA: {TenantID: "tn-sbom-list", ProjectRef: "proj-sbom-list", AppName: "api", Digest: sbomDigestA, Attempts: 2,
			PendingSince: time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)},
		"/api/" + sbomDigestB: {TenantID: "tn-sbom-list", ProjectRef: "", AppName: "api", Digest: sbomDigestB, Attempts: 0,
			PendingSince: time.Date(2026, 12, 29, 9, 4, 0, 0, time.UTC)},
	}
	if len(mine) != len(want) {
		t.Fatalf("pending images = %+v, want %+v", mine, want)
	}
	for k, w := range want {
		got := mine[k]
		if !got.PendingSince.Equal(w.PendingSince) {
			t.Errorf("pending image %s waits since %v, want %v", k, got.PendingSince, w.PendingSince)
		}
		got.PendingSince, w.PendingSince = time.Time{}, time.Time{}
		if got != w {
			t.Errorf("pending image %s = %+v, want %+v", k, got, w)
		}
	}
}

// An image of a project whose whole deletion is under way is listed as such, so the
// reconciler fails it instead of scanning a repository the deletion is removing. The
// deletion of one environment, or one already done, leaves the project's images to scan.
func TestSBOMImageStoreListsTheImagesOfAProjectBeingDeleted(t *testing.T) {
	ctx, tx := sbomTx(t)
	seedSBOMRows(t, ctx, tx, "sbom-del", []sbomRow{
		{"tn-sbom-del", "proj-sbom-del-whole", "api", sbomDigestA, "pending", 0},
		{"tn-sbom-del", "proj-sbom-del-env", "api", sbomDigestA, "pending", 0},
		{"tn-sbom-del", "proj-sbom-del-done", "api", sbomDigestA, "pending", 0},
		{"tn-sbom-del", "proj-sbom-del-live", "api", sbomDigestA, "pending", 0},
	})
	for _, d := range []struct{ project, environment, state string }{
		{"proj-sbom-del-whole", "", "deleting"},
		{"proj-sbom-del-env", "production", "deleting"},
		{"proj-sbom-del-done", "", "deleted"},
	} {
		var completed *time.Time
		if d.state == "deleted" {
			now := time.Now()
			completed = &now
		}
		if _, err := tx.Exec(ctx, `INSERT INTO project_deletions (tenant_id, project_id, project_name, environment, state, requested_by, completed_at)
			VALUES ('tn-sbom-del', $1, $1, $2, $3, 'user', $4)`, d.project, d.environment, d.state, completed); err != nil {
			t.Fatalf("seed the deletion of %s: %v", d.project, err)
		}
	}
	images, err := NewSBOMImageStore(&db.PgxTxAdapter{Tx: tx}).PendingImages(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, img := range images {
		if img.TenantID == "tn-sbom-del" {
			got[img.ProjectRef] = img.ProjectDeleting
		}
	}
	want := map[string]bool{"proj-sbom-del-whole": true, "proj-sbom-del-env": false, "proj-sbom-del-done": false, "proj-sbom-del-live": false}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("project being deleted, by project = %v, want %v", got, want)
	}
}

// Marking an image ready or failed moves its pending rows, every release of it, and no row
// of another image, project row or tenant, and no row already final.
func TestSBOMImageStoreMovesOnlyThePendingRowsOfTheImage(t *testing.T) {
	ctx, tx := sbomTx(t)
	ids := seedSBOMRows(t, ctx, tx, "sbom-move", []sbomRow{
		{"tn-sbom-move", "proj-sbom-move", "api", sbomDigestA, "pending", 0},
		{"tn-sbom-move", "proj-sbom-move", "api", sbomDigestA, "pending", 1},
		{"tn-sbom-move", "proj-sbom-move", "api", sbomDigestA, "failed", 0},
		{"tn-sbom-move", "proj-sbom-move", "web", sbomDigestA, "pending", 0},
		{"tn-sbom-move", "proj-sbom-other", "api", sbomDigestA, "pending", 0},
		{"tn-sbom-move-2", "proj-sbom-move-2", "api", sbomDigestA, "pending", 0},
		{"tn-sbom-move", "proj-sbom-move", "api", sbomDigestB, "pending", 0},
	})
	s := NewSBOMImageStore(&db.PgxTxAdapter{Tx: tx})
	img := SBOMImage{TenantID: "tn-sbom-move", ProjectRef: "proj-sbom-move", AppName: "api", Digest: sbomDigestA}
	n, err := s.MarkReady(ctx, img, SBOM{S3Key: "sbom/a.cdx.json", Format: "cyclonedx-json", ComponentCount: 4})
	if err != nil || n != 2 {
		t.Fatalf("MarkReady = %d, %v; want 2 rows", n, err)
	}
	if n, err := s.MarkReady(ctx, img, SBOM{S3Key: "sbom/again.cdx.json", Format: "cyclonedx-json", ComponentCount: 4}); err != nil || n != 0 {
		t.Errorf("a second MarkReady of the image moved %d rows (%v), want none", n, err)
	}
	other := SBOMImage{TenantID: "tn-sbom-move", ProjectRef: "proj-sbom-move", AppName: "api", Digest: sbomDigestB}
	if n, err := s.MarkFailed(ctx, other, "image no longer in the registry"); err != nil || n != 1 {
		t.Fatalf("MarkFailed = %d, %v; want 1 row", n, err)
	}
	// The SBOM is reported as made when the reconciler recorded it, not when the row was
	// written at 09:00.
	infos, err := NewAppAttestationStoreSqlc(&db.PgxTxAdapter{Tx: tx}).GetBuildAppAttestations(ctx, "tn-sbom-move", "sbom-move-b0")
	if err != nil || len(infos) != 1 {
		t.Fatalf("the attestations of build sbom-move-b0 = %+v, %v", infos, err)
	}
	if generated, err := time.Parse(time.RFC3339Nano, infos[0].SBOMGeneratedAt); err != nil || !generated.After(time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("the SBOM recorded by MarkReady is reported generated at %q, the time its row was written", infos[0].SBOMGeneratedAt)
	}
	got := sbomStatuses(t, ctx, tx, ids)
	want := []string{"ready/0/sbom/a.cdx.json", "ready/1/sbom/a.cdx.json", "failed/0", "pending/0", "pending/0", "pending/0", "failed/0"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %s, want %s", i, got[i], want[i])
		}
	}
}

// A ready SBOM of the image is found for a pending row of a later release; a failed row
// of the image is no SBOM.
func TestSBOMImageStoreFindsAReadySBOMOfTheSameImage(t *testing.T) {
	ctx, tx := sbomTx(t)
	ids := seedSBOMRows(t, ctx, tx, "sbom-ready", []sbomRow{
		{"tn-sbom-ready", "proj-sbom-ready", "api", sbomDigestA, "ready", 0},
		{"tn-sbom-ready", "proj-sbom-ready", "api", sbomDigestA, "pending", 0},
		{"tn-sbom-ready", "proj-sbom-ready", "api", sbomDigestB, "failed", 0},
	})
	s := NewSBOMImageStore(&db.PgxTxAdapter{Tx: tx})
	sbom, ok, err := s.ReadySBOM(ctx, SBOMImage{TenantID: "tn-sbom-ready", ProjectRef: "proj-sbom-ready", AppName: "api", Digest: sbomDigestA})
	if err != nil || !ok || sbom != (SBOM{S3Key: "sbom/" + ids[0] + ".cdx.json", Format: "cyclonedx-json", ComponentCount: 7}) {
		t.Errorf("ReadySBOM = %+v, %v, %v; want the first row's", sbom, ok, err)
	}
	if _, ok, err := s.ReadySBOM(ctx, SBOMImage{TenantID: "tn-sbom-ready", ProjectRef: "proj-sbom-ready", AppName: "api", Digest: sbomDigestB}); err != nil || ok {
		t.Errorf("ReadySBOM of an image whose only row failed found one (%v)", err)
	}
}

// The other order: a release that reused the image is pending while an earlier release of it
// is made ready afterwards. The pending row gets that SBOM too.
func TestSBOMImageStoreFindsAReadySBOMWrittenAfterThePendingRow(t *testing.T) {
	ctx, tx := sbomTx(t)
	ids := seedSBOMRows(t, ctx, tx, "sbom-later", []sbomRow{
		{"tn-sbom-later", "proj-sbom-later", "api", sbomDigestA, "pending", 0},
		{"tn-sbom-later", "proj-sbom-later", "api", sbomDigestA, "ready", 0},
	})
	s := NewSBOMImageStore(&db.PgxTxAdapter{Tx: tx})
	img := SBOMImage{TenantID: "tn-sbom-later", ProjectRef: "proj-sbom-later", AppName: "api", Digest: sbomDigestA}
	sbom, ok, err := s.ReadySBOM(ctx, img)
	if err != nil || !ok || sbom.S3Key != "sbom/"+ids[1]+".cdx.json" {
		t.Fatalf("ReadySBOM = %+v, %v, %v; want the later row's", sbom, ok, err)
	}
	if n, err := s.MarkReady(ctx, img, sbom); err != nil || n != 1 {
		t.Fatalf("MarkReady = %d, %v; want the pending row", n, err)
	}
	if got := sbomStatuses(t, ctx, tx, ids); got[0] != "ready/0/sbom/"+ids[1]+".cdx.json" {
		t.Errorf("the pending row became %s", got[0])
	}
}

// An attempt is counted once: the image moves from the attempt seen to the next, and a
// second count of the same attempt moves nothing.
func TestSBOMImageStoreCountsAnAttemptOnce(t *testing.T) {
	ctx, tx := sbomTx(t)
	ids := seedSBOMRows(t, ctx, tx, "sbom-count", []sbomRow{
		{"tn-sbom-count", "proj-sbom-count", "api", sbomDigestA, "pending", 1},
		{"tn-sbom-count", "proj-sbom-count", "api", sbomDigestA, "pending", 0},
	})
	s := NewSBOMImageStore(&db.PgxTxAdapter{Tx: tx})
	img := SBOMImage{TenantID: "tn-sbom-count", ProjectRef: "proj-sbom-count", AppName: "api", Digest: sbomDigestA}
	if ok, err := s.CountAttempt(ctx, img, 0); err != nil || ok {
		t.Errorf("counting attempt 0 of an image at attempt 1 = %v (%v), want no change", ok, err)
	}
	if ok, err := s.CountAttempt(ctx, img, 1); err != nil || !ok {
		t.Fatalf("counting attempt 1 = %v (%v), want counted", ok, err)
	}
	if ok, err := s.CountAttempt(ctx, img, 1); err != nil || ok {
		t.Errorf("counting attempt 1 twice = %v (%v), want the second to change nothing", ok, err)
	}
	if got := sbomStatuses(t, ctx, tx, ids); got[0] != "pending/2" || got[1] != "pending/2" {
		t.Errorf("rows = %v, want both at attempt 2", got)
	}
}

// Two reconcilers that saw the same attempt end count it once, whichever commits first: the
// second one's UPDATE waits on the first one's rows, then finds them past the attempt.
func TestSBOMImageStoreCountsAnAttemptOnceAcrossTwoReconcilers(t *testing.T) {
	dsn := servicetest.Address(t, servicetest.Postgres, "LOOP_RUNTIME_E2E_DATABASE_URL")
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	prefix := "sbom-race"
	cleanup := func() {
		for _, q := range []string{
			`DELETE FROM release_app_attestations WHERE tenant_id = 'tn-sbom-race'`,
			`DELETE FROM releases WHERE tenant_id = 'tn-sbom-race'`,
			`DELETE FROM builds WHERE tenant_id = 'tn-sbom-race'`,
			`DELETE FROM projects WHERE tenant_id = 'tn-sbom-race'`,
			`DELETE FROM tenants WHERE id = 'tn-sbom-race'`,
			`DELETE FROM accounts WHERE id = '` + prefix + `-a'`,
			`DELETE FROM users WHERE id = '` + prefix + `-u'`,
		} {
			if _, err := pool.Exec(ctx, q); err != nil {
				t.Fatalf("clean up %q: %v", q, err)
			}
		}
	}
	cleanup()
	t.Cleanup(cleanup)
	seedSBOMRows(t, ctx, pool, prefix, []sbomRow{
		{"tn-sbom-race", "proj-sbom-race", "api", sbomDigestA, "pending", 0},
		{"tn-sbom-race", "proj-sbom-race", "api", sbomDigestA, "pending", 0},
	})
	img := SBOMImage{TenantID: "tn-sbom-race", ProjectRef: "proj-sbom-race", AppName: "api", Digest: sbomDigestA}

	first, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Rollback(ctx) }()
	if ok, err := NewSBOMImageStore(&db.PgxTxAdapter{Tx: first}).CountAttempt(ctx, img, 0); err != nil || !ok {
		t.Fatalf("the first count = %v (%v), want counted", ok, err)
	}
	var firstPID int
	if err := first.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&firstPID); err != nil {
		t.Fatal(err)
	}
	// The second reconciler is a pool of one connection, so its PID is the one that blocks.
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	second, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(second.Close)
	var secondPID int
	if err := second.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&secondPID); err != nil {
		t.Fatal(err)
	}
	type result struct {
		ok  bool
		err error
	}
	done := make(chan result, 1)
	go func() {
		ok, err := NewSBOMImageStore(&db.PgxAdapter{Pool: second}).CountAttempt(ctx, img, 0)
		done <- result{ok, err}
	}()
	// The barrier: the second count is blocked by the first transaction.
	for {
		var blocked bool
		if err := pool.QueryRow(ctx, `SELECT $1::int = ANY(pg_blocking_pids($2))`, firstPID, secondPID).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case r := <-done:
			t.Fatalf("the second count returned %v (%v) before the first committed", r.ok, r.err)
		default:
		}
	}
	if err := first.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if r := <-done; r.err != nil || r.ok {
		t.Errorf("the second count of the same attempt = %v (%v), want no change", r.ok, r.err)
	}
	var attempts []int
	rows, err := pool.Query(ctx, `SELECT sbom_attempts FROM release_app_attestations WHERE tenant_id = 'tn-sbom-race' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		attempts = append(attempts, n)
	}
	if len(attempts) != 2 || attempts[0] != 1 || attempts[1] != 1 {
		t.Errorf("attempts after two counts of attempt 0 = %v, want [1 1]", attempts)
	}
}

// A row saved with its SBOM is ready; one saved without waits for the reconciler.
func TestSavedAttestationsArePendingUntilTheyCarryAnSBOM(t *testing.T) {
	ctx, tx := sbomTx(t)
	ids := seedSBOMRows(t, ctx, tx, "sbom-save", []sbomRow{{"tn-sbom-save", "proj-sbom-save", "api", sbomDigestA, "pending", 0}})
	if _, err := tx.Exec(ctx, `DELETE FROM release_app_attestations WHERE id = $1`, ids[0]); err != nil {
		t.Fatal(err)
	}
	s := NewAppAttestationStoreSqlc(nil)
	sig, at, key, format, count := "sig", time.Now(), "sbom/web.cdx.json", "cyclonedx-json", 2
	err := s.SaveAppAttestationsTx(ctx, &db.PgxTxAdapter{Tx: tx}, "sbom-save-r0", "tn-sbom-save", []AppAttestation{
		{AppName: "api", ImageDigest: sbomDigestA, ImageSignature: &sig, SignedAt: &at},
		{AppName: "web", ImageDigest: sbomDigestB, ImageSignature: &sig, SignedAt: &at, SBOMS3Key: &key, SBOMFormat: &format, SBOMComponentCount: &count},
	})
	if err != nil {
		t.Fatal(err)
	}
	for app, want := range map[string]string{"api": "pending", "web": "ready"} {
		var status string
		if err := tx.QueryRow(ctx, `SELECT sbom_status FROM release_app_attestations WHERE release_id = 'sbom-save-r0' AND app_name = $1`, app).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != want {
			t.Errorf("%s saved %s, want %s", app, status, want)
		}
	}
}
