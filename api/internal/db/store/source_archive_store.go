// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// PostgresSourceArchiveStore keeps the archive each source reference of a
// tenant resolves to (source_archives, migration 000091).
//
// Each call acts in the tenant it names (dbtx.WithTenantScope): a GitHub push
// and a preview record and resolve archives from paths with no user, and the
// request pool's tenant tables are fail-closed under Row Level Security.
type PostgresSourceArchiveStore struct {
	DB db.DBTX
}

var _ sourcearchive.Registry = (*PostgresSourceArchiveStore)(nil)

// Record keeps the archive of a reference, and refuses a reference that is
// already recorded with other bytes.
func (s *PostgresSourceArchiveStore) Record(ctx context.Context, tenantID, ref string, rec sourcearchive.Record) error {
	ctx = dbtx.WithTenantScope(ctx, tenantID)
	kept, err := generated.New().RecordSourceArchive(ctx, db.Generated(s.DB), generated.RecordSourceArchiveParams{
		TenantID:  tenantID,
		SourceRef: ref,
		Digest:    rec.Digest,
		SizeBytes: rec.Size,
		Origin:    string(rec.Origin),
		CommitSha: rec.CommitSHA,
	})
	if err != nil {
		return fmt.Errorf("source archive store: record %s of %s: %w", ref, tenantID, err)
	}
	if kept.Digest != rec.Digest || kept.SizeBytes != rec.Size {
		return fmt.Errorf("%w: %s of %s is %s (%d bytes), not %s (%d bytes)",
			sourcearchive.ErrReferenceConflict, ref, tenantID, kept.Digest, kept.SizeBytes, rec.Digest, rec.Size)
	}
	return nil
}

// Lookup returns the archive of a reference, or sourcearchive.ErrNotRecorded.
func (s *PostgresSourceArchiveStore) Lookup(ctx context.Context, tenantID, ref string) (sourcearchive.Record, error) {
	ctx = dbtx.WithTenantScope(ctx, tenantID)
	row, err := generated.New().GetSourceArchive(ctx, db.Generated(s.DB), generated.GetSourceArchiveParams{
		TenantID: tenantID, SourceRef: ref,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return sourcearchive.Record{}, fmt.Errorf("%w: %s of %s", sourcearchive.ErrNotRecorded, ref, tenantID)
	}
	if err != nil {
		return sourcearchive.Record{}, fmt.Errorf("source archive store: read %s of %s: %w", ref, tenantID, err)
	}
	return sourcearchive.Record{
		Archive:   sourcearchive.Archive{Digest: row.Digest, Size: row.SizeBytes},
		Origin:    sourcearchive.Origin(row.Origin),
		CommitSHA: row.CommitSha,
	}, nil
}
