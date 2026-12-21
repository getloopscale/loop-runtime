// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// PostgresSourceArchiveStore keeps the archive each source reference of a
// tenant resolves to (source_archives, migration 000091), where each upload
// came from (source_uploads), and collects the archives nothing needs.
//
// Each tenant call acts in the tenant it names (dbtx.WithTenantScope): a GitHub
// push and a preview record and resolve archives from paths with no user, and
// the request pool's tenant tables are fail-closed under Row Level Security.
// The collector runs on the worker pool, across tenants.
type PostgresSourceArchiveStore struct {
	DB *db.PgxAdapter
}

var (
	_ sourcearchive.Registry         = (*PostgresSourceArchiveStore)(nil)
	_ sourcearchive.CollectableStore = (*PostgresSourceArchiveStore)(nil)
)

// inTx runs fn in one transaction of the store's pool.
func (s *PostgresSourceArchiveStore) inTx(ctx context.Context, fn func(q generated.DBTX) error) error {
	if s.DB == nil || s.DB.Pool == nil {
		return errors.New("source archive store: no pool")
	}
	tx, err := s.DB.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("source archive store: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after a successful Commit
	if err := fn(db.Generated(&db.PgxTxAdapter{Tx: tx})); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("source archive store: commit: %w", err)
	}
	return nil
}

// Record keeps the archive of a reference and marks it used, and refuses a
// reference that is already recorded with other bytes. It holds the archive's
// lock, so a collector deleting the same object waits or is waited for. An
// upload's provenance is kept per upload, beside the reference.
func (s *PostgresSourceArchiveStore) Record(ctx context.Context, tenantID, ref string, rec sourcearchive.Record) error {
	ctx = dbtx.WithTenantScope(ctx, tenantID)
	archiveCommit := rec.CommitSHA
	if rec.Origin == sourcearchive.OriginUpload {
		archiveCommit = ""
	}
	q := generated.New()
	return s.inTx(ctx, func(tx generated.DBTX) error {
		if err := q.LockSourceDigest(ctx, tx, generated.LockSourceDigestParams{TenantID: tenantID, Digest: rec.Digest}); err != nil {
			return fmt.Errorf("source archive store: lock %s of %s: %w", rec.Digest, tenantID, err)
		}
		kept, err := q.RecordSourceArchive(ctx, tx, generated.RecordSourceArchiveParams{
			TenantID:  tenantID,
			SourceRef: ref,
			Digest:    rec.Digest,
			SizeBytes: rec.Size,
			Origin:    string(rec.Origin),
			CommitSha: archiveCommit,
		})
		if err != nil {
			return fmt.Errorf("source archive store: record %s of %s: %w", ref, tenantID, err)
		}
		if kept.Digest != rec.Digest || kept.SizeBytes != rec.Size {
			return fmt.Errorf("%w: %s of %s is %s (%d bytes), not %s (%d bytes)",
				sourcearchive.ErrReferenceConflict, ref, tenantID, kept.Digest, kept.SizeBytes, rec.Digest, rec.Size)
		}
		if rec.Origin != sourcearchive.OriginUpload {
			return nil
		}
		if err := q.RecordSourceUpload(ctx, tx, generated.RecordSourceUploadParams{
			TenantID: tenantID, SourceRef: ref, CommitSha: rec.CommitSHA, TreeModified: rec.TreeModified,
		}); err != nil {
			return fmt.Errorf("source archive store: record the upload of %s for %s: %w", ref, tenantID, err)
		}
		return nil
	})
}

// Lookup returns the archive of a reference and marks it used, or
// sourcearchive.ErrNotRecorded.
func (s *PostgresSourceArchiveStore) Lookup(ctx context.Context, tenantID, ref string) (sourcearchive.Record, error) {
	ctx = dbtx.WithTenantScope(ctx, tenantID)
	row, err := generated.New().ResolveSourceArchive(ctx, db.Generated(s.DB), generated.ResolveSourceArchiveParams{
		TenantID: tenantID, SourceRef: ref,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return sourcearchive.Record{}, fmt.Errorf("%w: %s of %s", sourcearchive.ErrNotRecorded, ref, tenantID)
	}
	if err != nil {
		return sourcearchive.Record{}, fmt.Errorf("source archive store: resolve %s of %s: %w", ref, tenantID, err)
	}
	return sourcearchive.Record{
		Archive:   sourcearchive.Archive{Digest: row.Digest, Size: row.SizeBytes},
		Origin:    sourcearchive.Origin(row.Origin),
		CommitSHA: row.CommitSha,
	}, nil
}

// Uploads returns the provenance of every upload of a reference, newest first.
func (s *PostgresSourceArchiveStore) Uploads(ctx context.Context, tenantID, ref string) ([]sourcearchive.Record, error) {
	ctx = dbtx.WithTenantScope(ctx, tenantID)
	rows, err := generated.New().ListSourceUploads(ctx, db.Generated(s.DB), generated.ListSourceUploadsParams{
		TenantID: tenantID, SourceRef: ref,
	})
	if err != nil {
		return nil, fmt.Errorf("source archive store: list the uploads of %s for %s: %w", ref, tenantID, err)
	}
	out := make([]sourcearchive.Record, 0, len(rows))
	for _, r := range rows {
		out = append(out, sourcearchive.Record{Origin: sourcearchive.OriginUpload, CommitSHA: r.CommitSha, TreeModified: r.TreeModified})
	}
	return out, nil
}

func timestamptz(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

// CollectableDigests lists archives no build references and no stage or build
// used since unusedSince. It must run on the worker pool: it reads across
// tenants.
func (s *PostgresSourceArchiveStore) CollectableDigests(ctx context.Context, unusedSince time.Time, maxDigests int) ([]sourcearchive.Stored, error) {
	rows, err := generated.New().ListCollectableSourceDigests(ctx, db.Generated(s.DB), generated.ListCollectableSourceDigestsParams{
		UnusedSince: timestamptz(unusedSince), MaxDigests: int32(min(maxDigests, 1<<20)), //nolint:gosec // bounded above
	})
	if err != nil {
		return nil, fmt.Errorf("source archive store: list collectable archives: %w", err)
	}
	out := make([]sourcearchive.Stored, 0, len(rows))
	for _, r := range rows {
		out = append(out, sourcearchive.Stored{TenantID: r.TenantID, Digest: r.Digest})
	}
	return out, nil
}

// Collect deletes every reference of one archive under its lock, if it is
// still collectable, and removes the object before the deletion commits: a
// failed removal keeps the references, and a stage of the same archive waits
// for the lock and then records and uploads it afresh.
func (s *PostgresSourceArchiveStore) Collect(ctx context.Context, st sourcearchive.Stored, unusedSince time.Time, removeObject func(context.Context) error) (bool, error) {
	q := generated.New()
	deleted := false
	err := s.inTx(ctx, func(tx generated.DBTX) error {
		if err := q.LockSourceDigest(ctx, tx, generated.LockSourceDigestParams{TenantID: st.TenantID, Digest: st.Digest}); err != nil {
			return fmt.Errorf("source archive store: lock %s of %s: %w", st.Digest, st.TenantID, err)
		}
		n, err := q.DeleteCollectableSourceArchives(ctx, tx, generated.DeleteCollectableSourceArchivesParams{
			TenantID: st.TenantID, Digest: st.Digest, UnusedSince: timestamptz(unusedSince),
		})
		if err != nil {
			return fmt.Errorf("source archive store: delete the references of %s for %s: %w", st.Digest, st.TenantID, err)
		}
		if n == 0 {
			return nil
		}
		if err := removeObject(ctx); err != nil {
			return fmt.Errorf("source archive store: remove the object of %s for %s: %w", st.Digest, st.TenantID, err)
		}
		deleted = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return deleted, nil
}
