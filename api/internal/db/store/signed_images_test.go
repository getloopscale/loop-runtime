// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"github.com/getloopscale/loop-runtime/pkg/naming"

	"github.com/jackc/pgx/v5"
)

func TestAppAttestationStoreSqlc_FindSignedImages_RejectsEmptyInputs(t *testing.T) {
	// Validation fires before s.gen(tx); a zero store is safe.
	s := &AppAttestationStoreSqlc{}
	for _, in := range [][5]string{{"", "p", "r", "c", "d"}, {"t", "", "r", "c", "d"}, {"t", "p", "", "c", "d"}, {"t", "p", "r", "", "d"}, {"t", "p", "r", "c", ""}} {
		_, err := s.FindSignedImages(context.Background(), nil, in[0], in[1], naming.ProjectRef(in[2]), in[3], in[4])
		if !errors.Is(err, loopruntimeerrors.ErrMissingField) {
			t.Errorf("FindSignedImages(%q) error = %v, want ErrMissingField", in, err)
		}
	}
}

// TestAppAttestationStoreSqlc_FindSignedImages_RealPG runs the query against a
// Postgres loaded with schema.gen.sql (LOOP_RUNTIME_E2E_DATABASE_URL). It seeds
// inside a transaction it rolls back, so it leaves no rows behind.
func TestAppAttestationStoreSqlc_FindSignedImages_RealPG(t *testing.T) {
	dsn := os.Getenv("LOOP_RUNTIME_E2E_DATABASE_URL")
	if dsn == "" {
		t.Skip("LOOP_RUNTIME_E2E_DATABASE_URL not set: real-PG query test skipped")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	base := time.Date(2026, 11, 24, 9, 0, 0, 0, time.UTC)
	type seed struct {
		tenant, project, commit, app, digest string
		signed                               bool
		at                                   time.Duration
		source                               string // the build's source archive; "" for none
		ref                                  string // the project id the build was submitted under
	}
	src, other := strings.Repeat("a", 64), strings.Repeat("b", 64)
	const ref, recreated = "proj-0a1b2c3d", "proj-0e1f2a3b"
	seeds := []seed{
		{"tn-a", "web-shop", "c1", "api", "sha256:01", true, 0, src, ref},
		{"tn-a", "web-shop", "c1", "api", "sha256:02", true, time.Hour, src, ref}, // newest for api of this source
		{"tn-a", "web-shop", "c1", "web", "sha256:03", false, 0, src, ref},        // never signed
		{"tn-a", "web-shop", "c2", "api", "sha256:04", true, 2 * time.Hour, src, ref},
		{"tn-a", "other", "c1", "api", "sha256:05", true, 2 * time.Hour, src, ref},
		{"tn-b", "web-shop", "c1", "api", "sha256:06", true, 2 * time.Hour, src, ""},
		{"tn-a", "web-shop", "c1", "api", "sha256:07", true, 3 * time.Hour, other, ref}, // the same commit, other bytes
		{"tn-a", "web-shop", "c1", "api", "sha256:08", true, 4 * time.Hour, "", ref},    // made before sources were stored
		// A project of the same name deleted and made again: its images are in the repositories
		// of another project id, which the deletion emptied (#1252).
		{"tn-a", "web-shop", "c1", "api", "sha256:09", true, 5 * time.Hour, src, recreated},
		{"tn-a", "web-shop", "c1", "api", "sha256:10", true, 6 * time.Hour, src, ""}, // its project was deleted
	}
	for _, q := range []string{
		`INSERT INTO users (id, email, username) VALUES ('u-signed-images', 'signed-images@t.io', 'u-signed-images')`,
		`INSERT INTO accounts (id, display_name, owner_id) VALUES ('a-signed-images', 'signed-images', 'u-signed-images')`,
		`INSERT INTO tenants (id, slug, owner_id, account_id, cell_id) VALUES ('tn-a', 'tn-a', 'u-signed-images', 'a-signed-images', 'cell-0')`,
	} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
	for _, id := range []string{ref, recreated} {
		if _, err := tx.Exec(ctx, `INSERT INTO projects (id, tenant_id, name, created_by) VALUES ($1, 'tn-a', $1, 'u-signed-images')`, id); err != nil {
			t.Fatalf("seed project %s: %v", id, err)
		}
	}
	for i, sd := range seeds {
		buildID := "bld-signed-images-" + string(rune('a'+i))
		releaseID := "rel-signed-images-" + string(rune('a'+i))
		var sourceDigest *string
		var sourceSize *int64
		if sd.source != "" {
			size := int64(100)
			sourceDigest, sourceSize = &sd.source, &size
		}
		var projectRef *string
		if sd.ref != "" {
			projectRef = &sd.ref
		}
		if _, err := tx.Exec(ctx, `INSERT INTO builds (id, tenant_id, project_id, environment, status, correlation_id, created_by, commit_sha, cell_id, source_digest, source_size, project_ref)
			VALUES ($1, $2, $3, 'production', 'SUCCEEDED', 'corr', 'user', $4, 'cell-0', $5, $6, $7)`,
			buildID, sd.tenant, sd.project, sd.commit, sourceDigest, sourceSize, projectRef); err != nil {
			t.Fatalf("seed build %d: %v", i, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO releases (id, build_id, tenant_id, project_id, environment, status, correlation_id, created_by, cell_id)
			VALUES ($1, $2, $3, $4, 'production', 'SUPERSEDED', 'corr', 'user', 'cell-0')`,
			releaseID, buildID, sd.tenant, sd.project); err != nil {
			t.Fatalf("seed release %d: %v", i, err)
		}
		var signature *string
		var signedAt *time.Time
		if sd.signed {
			sig := "sig-" + sd.digest
			at := base.Add(sd.at)
			signature, signedAt = &sig, &at
		}
		if _, err := tx.Exec(ctx, `INSERT INTO release_app_attestations (id, release_id, tenant_id, app_name, image_digest, image_signature, signed_at, sbom_format, sbom_component_count, cell_id, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 'cyclonedx-json', 3, 'cell-0', $8)`,
			"raa-signed-images-"+string(rune('a'+i)), releaseID, sd.tenant, sd.app, sd.digest, signature, signedAt, base.Add(sd.at)); err != nil {
			t.Fatalf("seed attestation %d: %v", i, err)
		}
	}

	images, err := NewAppAttestationStoreSqlc(nil).FindSignedImages(ctx, &db.PgxTxAdapter{Tx: tx}, "tn-a", "web-shop", ref, "c1", src)
	if err != nil {
		t.Fatalf("FindSignedImages: %v", err)
	}

	want := db.ReusedImage{Digest: "sha256:02", Signature: "sig-sha256:02", SignedAt: base.Add(time.Hour),
		SBOMFormat: "cyclonedx-json", SBOMComponentCount: 3}
	if len(images) != 1 || images["api"] != want {
		t.Errorf("FindSignedImages = %+v, want only api = %+v", images, want)
	}
}
