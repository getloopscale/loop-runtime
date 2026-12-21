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
	// PublishWindow bounds a publish: the removal it intends before it stores its
	// object falls due once the window has passed, and the store step is cancelled at
	// half of it, so the object is written well before the collector may remove it.
	// Zero is DefaultPublishWindow.
	PublishWindow time.Duration
}

// DefaultPublishWindow is the PublishWindow of a store that sets none: an upload of
// the largest archive the platform accepts fits in half of it.
const DefaultPublishWindow = time.Hour

func (s *PostgresSourceArchiveStore) publishWindow() time.Duration {
	if s.PublishWindow > 0 {
		return s.PublishWindow
	}
	return DefaultPublishWindow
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

func (s *PostgresSourceArchiveStore) lock(ctx context.Context, tx generated.DBTX, tenantID, digest string) error {
	if err := generated.New().LockSourceDigest(ctx, tx, generated.LockSourceDigestParams{TenantID: tenantID, Digest: digest}); err != nil {
		return fmt.Errorf("source archive store: lock %s of %s: %w", digest, tenantID, err)
	}
	return nil
}

// Publish records ref as not resolvable together with a removal of the object
// due at the end of the publish window, runs storeObject, then makes ref
// resolvable, deletes that removal and keeps an upload's provenance. Both
// transactions hold the archive's lock; the object is stored between them, so a
// long upload holds no connection. A publish that cannot confirm (its tenant was
// deleted meanwhile) or never returns leaves the removal, and the collector
// deletes what it stored once the window has passed.
func (s *PostgresSourceArchiveStore) Publish(ctx context.Context, tenantID, ref string, rec sourcearchive.Record, storeObject func(context.Context) error) error {
	ctx = dbtx.WithTenantScope(ctx, tenantID)
	archiveCommit := rec.CommitSHA
	if rec.Origin == sourcearchive.OriginUpload {
		archiveCommit = ""
	}
	q := generated.New()
	err := s.inTx(ctx, func(tx generated.DBTX) error {
		if err := s.lock(ctx, tx, tenantID, rec.Digest); err != nil {
			return err
		}
		kept, err := q.ReserveSourceArchive(ctx, tx, generated.ReserveSourceArchiveParams{
			TenantID: tenantID, SourceRef: ref, Digest: rec.Digest, SizeBytes: rec.Size,
			Origin: string(rec.Origin), CommitSha: archiveCommit,
		})
		if err != nil {
			return fmt.Errorf("source archive store: reserve %s of %s: %w", ref, tenantID, err)
		}
		if kept.Digest != rec.Digest || kept.SizeBytes != rec.Size {
			return fmt.Errorf("%w: %s of %s is %s (%d bytes), not %s (%d bytes)",
				sourcearchive.ErrReferenceConflict, ref, tenantID, kept.Digest, kept.SizeBytes, rec.Digest, rec.Size)
		}
		if err := q.IntendSourcePublication(ctx, tx, generated.IntendSourcePublicationParams{
			TenantID: tenantID, Digest: rec.Digest, WindowSeconds: s.publishWindow().Seconds(),
		}); err != nil {
			return fmt.Errorf("source archive store: record the publish of %s for %s: %w", rec.Digest, tenantID, err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	storeCtx, cancel := context.WithTimeout(ctx, s.publishWindow()/2)
	err = storeObject(storeCtx)
	cancel()
	if err != nil {
		return fmt.Errorf("source archive store: store the object of %s for %s: %w", ref, tenantID, err)
	}
	return s.inTx(ctx, func(tx generated.DBTX) error {
		if err := s.lock(ctx, tx, tenantID, rec.Digest); err != nil {
			return err
		}
		n, err := q.ConfirmSourceArchive(ctx, tx, generated.ConfirmSourceArchiveParams{TenantID: tenantID, SourceRef: ref, Digest: rec.Digest})
		if err != nil {
			return fmt.Errorf("source archive store: confirm %s of %s: %w", ref, tenantID, err)
		}
		if n == 0 {
			return fmt.Errorf("source archive store: %s of %s was deleted while its object was stored; its removal stays queued", ref, tenantID)
		}
		if err := q.CancelSourceDeletion(ctx, tx, generated.CancelSourceDeletionParams{TenantID: tenantID, Digest: rec.Digest}); err != nil {
			return fmt.Errorf("source archive store: cancel the removal of %s for %s: %w", rec.Digest, tenantID, err)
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

// Lookup returns the archive of a resolvable reference and marks it used, or
// sourcearchive.ErrNotRecorded. It takes the archive's lock and reads the
// reference again under it, so a collector removing the archive is waited for
// and its result seen.
func (s *PostgresSourceArchiveStore) Lookup(ctx context.Context, tenantID, ref string) (sourcearchive.Record, error) {
	ctx = dbtx.WithTenantScope(ctx, tenantID)
	notRecorded := fmt.Errorf("%w: %s of %s", sourcearchive.ErrNotRecorded, ref, tenantID)
	q := generated.New()
	var out sourcearchive.Record
	err := s.inTx(ctx, func(tx generated.DBTX) error {
		digest, err := q.SourceArchiveDigest(ctx, tx, generated.SourceArchiveDigestParams{TenantID: tenantID, SourceRef: ref})
		if errors.Is(err, pgx.ErrNoRows) {
			return notRecorded
		}
		if err != nil {
			return fmt.Errorf("source archive store: read %s of %s: %w", ref, tenantID, err)
		}
		if err := s.lock(ctx, tx, tenantID, digest); err != nil {
			return err
		}
		row, err := q.ResolveSourceArchive(ctx, tx, generated.ResolveSourceArchiveParams{TenantID: tenantID, SourceRef: ref, Digest: digest})
		if errors.Is(err, pgx.ErrNoRows) {
			return notRecorded
		}
		if err != nil {
			return fmt.Errorf("source archive store: resolve %s of %s: %w", ref, tenantID, err)
		}
		out = sourcearchive.Record{
			Archive:   sourcearchive.Archive{Digest: row.Digest, Size: row.SizeBytes},
			Origin:    sourcearchive.Origin(row.Origin),
			CommitSHA: row.CommitSha,
		}
		return nil
	})
	if err != nil {
		return sourcearchive.Record{}, err
	}
	return out, nil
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

// QueueRemoval deletes every reference of one archive and queues the removal
// of its object, in one transaction under the archive's lock, if the archive
// is still collectable. The object is not touched here.
func (s *PostgresSourceArchiveStore) QueueRemoval(ctx context.Context, st sourcearchive.Stored, unusedSince time.Time) (bool, error) {
	q := generated.New()
	queued := false
	err := s.inTx(ctx, func(tx generated.DBTX) error {
		if err := s.lock(ctx, tx, st.TenantID, st.Digest); err != nil {
			return err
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
		if err := q.QueueSourceDeletion(ctx, tx, generated.QueueSourceDeletionParams{TenantID: st.TenantID, Digest: st.Digest}); err != nil {
			return fmt.Errorf("source archive store: queue the removal of %s for %s: %w", st.Digest, st.TenantID, err)
		}
		queued = true
		return nil
	})
	return queued, err
}

// QueuedRemovals lists at most maxDigests archives whose removal is queued,
// oldest first, across tenants, whether or not the tenant still exists.
func (s *PostgresSourceArchiveStore) QueuedRemovals(ctx context.Context, maxDigests int) ([]sourcearchive.Stored, error) {
	rows, err := generated.New().ListQueuedSourceDeletions(ctx, db.Generated(s.DB), int32(min(maxDigests, 1<<20))) //nolint:gosec // bounded above
	if err != nil {
		return nil, fmt.Errorf("source archive store: list queued removals: %w", err)
	}
	out := make([]sourcearchive.Stored, 0, len(rows))
	for _, r := range rows {
		out = append(out, sourcearchive.Stored{TenantID: r.TenantID, Digest: r.Digest})
	}
	return out, nil
}

// FinishRemoval removes the object of a queued archive and then its queue row,
// under the archive's lock. A removal a publish cancelled, or an archive a
// reference names again, is dropped from the queue with the object kept. When
// removeObject fails, or the commit after it does, the row stays and the next
// run removes the object again.
func (s *PostgresSourceArchiveStore) FinishRemoval(ctx context.Context, st sourcearchive.Stored, removeObject func(context.Context) error) (bool, error) {
	q := generated.New()
	removed := false
	err := s.inTx(ctx, func(tx generated.DBTX) error {
		if err := s.lock(ctx, tx, st.TenantID, st.Digest); err != nil {
			return err
		}
		held, err := q.QueuedSourceDeletionHeld(ctx, tx, generated.QueuedSourceDeletionHeldParams{TenantID: st.TenantID, Digest: st.Digest})
		if err != nil {
			return fmt.Errorf("source archive store: read the removal of %s for %s: %w", st.Digest, st.TenantID, err)
		}
		if !held.Queued {
			return nil
		}
		if !held.Referenced {
			if err := removeObject(ctx); err != nil {
				return fmt.Errorf("source archive store: remove the object of %s for %s: %w", st.Digest, st.TenantID, err)
			}
			removed = true
		}
		if err := q.DeleteQueuedSourceDeletion(ctx, tx, generated.DeleteQueuedSourceDeletionParams{TenantID: st.TenantID, Digest: st.Digest}); err != nil {
			return fmt.Errorf("source archive store: dequeue the removal of %s for %s: %w", st.Digest, st.TenantID, err)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return removed, nil
}
