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
	// StoreTimeout bounds the store step of a publish, which runs inside the
	// write transaction with its locks held. Zero is DefaultStoreTimeout.
	StoreTimeout time.Duration
}

// DefaultStoreTimeout is the StoreTimeout of a store that sets none.
const DefaultStoreTimeout = 30 * time.Minute

// ErrPublicationAbandoned is a publish whose tenant, reference or attempt was gone
// when it came to store its object: it stored nothing.
var ErrPublicationAbandoned = errors.New("source archive store: the publish was abandoned before its object was stored")

var (
	_ sourcearchive.Registry         = (*PostgresSourceArchiveStore)(nil)
	_ sourcearchive.CollectableStore = (*PostgresSourceArchiveStore)(nil)
	_ sourcearchive.ReconcileStore   = (*PostgresSourceArchiveStore)(nil)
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

func (s *PostgresSourceArchiveStore) lockTenant(ctx context.Context, tx generated.DBTX, tenantID string) error {
	_, err := generated.New().LockTenantForSourcePublication(ctx, tx, tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: tenant %s is gone", ErrPublicationAbandoned, tenantID)
	}
	if err != nil {
		return fmt.Errorf("source archive store: lock tenant %s: %w", tenantID, err)
	}
	return nil
}

func uuidOf(id string) (pgtype.UUID, error) {
	var u pgtype.UUID
	if err := u.Scan(id); err != nil {
		return u, fmt.Errorf("source archive store: publication id %q: %w", id, err)
	}
	return u, nil
}

// Publish reserves ref, then writes its object and makes it resolvable: Reserve
// and then Write.
func (s *PostgresSourceArchiveStore) Publish(ctx context.Context, tenantID, ref string, rec sourcearchive.Record, storeObject func(context.Context) error) error {
	publication, err := s.Reserve(ctx, tenantID, ref, rec)
	if err != nil {
		return err
	}
	return s.Write(ctx, tenantID, ref, publication, rec, storeObject)
}

// Reserve records ref as not resolvable and one attempt to publish it, under
// the tenant's key share lock and then the archive's lock, and returns the
// attempt's id. A reference already recorded with other bytes is refused.
func (s *PostgresSourceArchiveStore) Reserve(ctx context.Context, tenantID, ref string, rec sourcearchive.Record) (string, error) {
	ctx = dbtx.WithTenantScope(ctx, tenantID)
	archiveCommit := rec.CommitSHA
	if rec.Origin == sourcearchive.OriginUpload {
		archiveCommit = ""
	}
	q := generated.New()
	var publication string
	err := s.inTx(ctx, func(tx generated.DBTX) error {
		if err := s.lockTenant(ctx, tx, tenantID); err != nil {
			return err
		}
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
		publication, err = q.InsertSourcePublication(ctx, tx, generated.InsertSourcePublicationParams{
			TenantID: tenantID, SourceRef: ref, Digest: rec.Digest,
		})
		if err != nil {
			return fmt.Errorf("source archive store: record the publish of %s for %s: %w", ref, tenantID, err)
		}
		return nil
	})
	return publication, err
}

// Write stores the object of a reserved publish and makes its reference
// resolvable, in one transaction that takes the tenant's key share lock and the
// archive's lock, in that order, and holds both through the store and the
// confirmation. It first checks that the tenant, the reference and this attempt
// are still there; when one is gone it stores nothing and returns
// ErrPublicationAbandoned. It deletes only this attempt's row. A store that
// fails, or a connection lost while it runs, rolls everything back and leaves
// the attempt for the reconciler.
func (s *PostgresSourceArchiveStore) Write(ctx context.Context, tenantID, ref, publication string, rec sourcearchive.Record, storeObject func(context.Context) error) error {
	ctx = dbtx.WithTenantScope(ctx, tenantID)
	id, err := uuidOf(publication)
	if err != nil {
		return err
	}
	q := generated.New()
	return s.inTx(ctx, func(tx generated.DBTX) error {
		if err := s.lockTenant(ctx, tx, tenantID); err != nil {
			return err
		}
		if err := s.lock(ctx, tx, tenantID, rec.Digest); err != nil {
			return err
		}
		live, err := q.SourcePublicationLive(ctx, tx, generated.SourcePublicationLiveParams{
			PublicationID: id, TenantID: tenantID, SourceRef: ref, Digest: rec.Digest, SizeBytes: rec.Size,
		})
		if err != nil {
			return fmt.Errorf("source archive store: check the publish of %s for %s: %w", ref, tenantID, err)
		}
		if !live {
			return fmt.Errorf("%w: the reservation of %s for %s is gone", ErrPublicationAbandoned, ref, tenantID)
		}
		timeout := s.StoreTimeout
		if timeout <= 0 {
			timeout = DefaultStoreTimeout
		}
		storeCtx, cancel := context.WithTimeout(ctx, timeout)
		err = storeObject(storeCtx)
		cancel()
		if err != nil {
			return fmt.Errorf("source archive store: store the object of %s for %s: %w", ref, tenantID, err)
		}
		n, err := q.ConfirmSourceArchive(ctx, tx, generated.ConfirmSourceArchiveParams{TenantID: tenantID, SourceRef: ref, Digest: rec.Digest})
		if err != nil {
			return fmt.Errorf("source archive store: confirm %s of %s: %w", ref, tenantID, err)
		}
		if n == 0 {
			return fmt.Errorf("source archive store: %s of %s vanished under its locks", ref, tenantID)
		}
		if err := q.DeleteSourcePublication(ctx, tx, id); err != nil {
			return fmt.Errorf("source archive store: finish the publish of %s for %s: %w", ref, tenantID, err)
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
// reference or a publish in flight names again, is dropped from the queue with
// the object kept. When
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
		if held.Referenced == nil {
			return fmt.Errorf("source archive store: read the removal of %s for %s: no answer", st.Digest, st.TenantID)
		}
		if !*held.Referenced {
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

// StalePublications lists at most maxRows publishes, across tenants, that
// started before startedBefore and never finished.
func (s *PostgresSourceArchiveStore) StalePublications(ctx context.Context, startedBefore time.Time, maxRows int) ([]sourcearchive.Publication, error) {
	rows, err := generated.New().ListStaleSourcePublications(ctx, db.Generated(s.DB), generated.ListStaleSourcePublicationsParams{
		StartedBefore: timestamptz(startedBefore), MaxRows: int32(min(maxRows, 1<<20)), //nolint:gosec // bounded above
	})
	if err != nil {
		return nil, fmt.Errorf("source archive store: list unfinished publishes: %w", err)
	}
	out := make([]sourcearchive.Publication, 0, len(rows))
	for _, r := range rows {
		out = append(out, sourcearchive.Publication{ID: r.PublicationID, TenantID: r.TenantID, Ref: r.SourceRef, Digest: r.Digest})
	}
	return out, nil
}

// AbandonPublication drops one unfinished publish, under the archive's lock,
// and the reference it reserved when that is still not ready and no other
// publish of it is in flight. A write of the publish that comes later finds it
// gone and stores nothing.
func (s *PostgresSourceArchiveStore) AbandonPublication(ctx context.Context, p sourcearchive.Publication) error {
	id, err := uuidOf(p.ID)
	if err != nil {
		return err
	}
	return s.inTx(ctx, func(tx generated.DBTX) error {
		if err := s.lock(ctx, tx, p.TenantID, p.Digest); err != nil {
			return err
		}
		if _, err := generated.New().AbandonSourcePublication(ctx, tx, id); err != nil {
			return fmt.Errorf("source archive store: abandon the publish %s of %s: %w", p.ID, p.TenantID, err)
		}
		return nil
	})
}

func (s *PostgresSourceArchiveStore) accounted(ctx context.Context, tx generated.DBTX, st sourcearchive.Stored) (bool, error) {
	accounted, err := generated.New().SourceObjectAccounted(ctx, tx, generated.SourceObjectAccountedParams{TenantID: st.TenantID, Digest: st.Digest})
	if err != nil {
		return false, fmt.Errorf("source archive store: account for %s of %s: %w", st.Digest, st.TenantID, err)
	}
	if accounted == nil {
		return false, fmt.Errorf("source archive store: account for %s of %s: no answer", st.Digest, st.TenantID)
	}
	return *accounted, nil
}

// ObjectAccounted reports whether a reference, a publish in flight or a queued
// removal accounts for an archive object, without its lock: a cheap first look
// that RemoveOrphan repeats under the lock.
func (s *PostgresSourceArchiveStore) ObjectAccounted(ctx context.Context, st sourcearchive.Stored) (bool, error) {
	return s.accounted(ctx, db.Generated(s.DB), st)
}

// RemoveOrphan runs removeObject for an archive object nothing accounts for,
// under the archive's lock, after checking again that nothing does. A publish
// of the archive waits for the lock and then stores the object anew.
func (s *PostgresSourceArchiveStore) RemoveOrphan(ctx context.Context, st sourcearchive.Stored, removeObject func(context.Context) error) (bool, error) {
	removed := false
	err := s.inTx(ctx, func(tx generated.DBTX) error {
		if err := s.lock(ctx, tx, st.TenantID, st.Digest); err != nil {
			return err
		}
		accounted, err := s.accounted(ctx, tx, st)
		if err != nil || accounted {
			return err
		}
		if err := removeObject(ctx); err != nil {
			return fmt.Errorf("source archive store: remove the orphan %s of %s: %w", st.Digest, st.TenantID, err)
		}
		removed = true
		return nil
	})
	return removed, err
}
