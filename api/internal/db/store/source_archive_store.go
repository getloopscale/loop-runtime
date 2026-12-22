// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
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
func (s *PostgresSourceArchiveStore) Publish(ctx context.Context, tenantID, ref string, rec sourcearchive.Record, storeObject func(ctx context.Context, key string) error) error {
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
// resolve to it, in one transaction that takes the tenant's key share lock and
// the archive's lock, in that order, and holds both through the store and the
// confirmation. It first checks that the tenant, the reference and this attempt
// are still there; when one is gone it stores nothing and returns
// ErrPublicationAbandoned. The object is written under this attempt's id
// (sourcearchive.ObjectKey), a key nothing else writes or removes before this
// attempt is gone. A reference that already resolves keeps its object, and a
// reference of an archive another reference resolves gets that object; neither
// stores anything. It deletes only this attempt's row. A store that fails, or a
// connection lost while it runs, rolls everything back and leaves the attempt
// for the reconciler.
func (s *PostgresSourceArchiveStore) Write(ctx context.Context, tenantID, ref, publication string, rec sourcearchive.Record, storeObject func(ctx context.Context, key string) error) error {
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
		current, err := q.SourceArchiveObject(ctx, tx, generated.SourceArchiveObjectParams{TenantID: tenantID, SourceRef: ref})
		if err != nil {
			return fmt.Errorf("source archive store: read the object of %s for %s: %w", ref, tenantID, err)
		}
		if current == "" {
			if err := s.storeAndConfirm(ctx, tx, tenantID, ref, publication, rec, storeObject); err != nil {
				return err
			}
		}
		if err := q.DeleteSourcePublication(ctx, tx, id); err != nil {
			return fmt.Errorf("source archive store: finish the publish of %s for %s: %w", ref, tenantID, err)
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

// storeAndConfirm points a reference that resolves to nothing at the object
// another reference of its archive resolves to or, when none does, at the
// object it stores under the attempt's id. Inside Write, under both locks.
func (s *PostgresSourceArchiveStore) storeAndConfirm(ctx context.Context, tx generated.DBTX, tenantID, ref, publication string, rec sourcearchive.Record, storeObject func(ctx context.Context, key string) error) error {
	q := generated.New()
	object, err := q.ResolvedObjectOfArchive(ctx, tx, generated.ResolvedObjectOfArchiveParams{TenantID: tenantID, Digest: rec.Digest})
	if err != nil {
		return fmt.Errorf("source archive store: read the object of %s for %s: %w", rec.Digest, tenantID, err)
	}
	if object == "" {
		object = publication
		timeout := s.StoreTimeout
		if timeout <= 0 {
			timeout = DefaultStoreTimeout
		}
		storeCtx, cancel := context.WithTimeout(ctx, timeout)
		err := storeObject(storeCtx, sourcearchive.ObjectKey(tenantID, rec.Digest, object))
		cancel()
		if err != nil {
			return fmt.Errorf("source archive store: store the object of %s for %s: %w", ref, tenantID, err)
		}
	}
	objectID, err := uuidOf(object)
	if err != nil {
		return err
	}
	n, err := q.ConfirmSourceArchive(ctx, tx, generated.ConfirmSourceArchiveParams{ObjectID: objectID, TenantID: tenantID, SourceRef: ref, Digest: rec.Digest})
	if err != nil {
		return fmt.Errorf("source archive store: confirm %s of %s: %w", ref, tenantID, err)
	}
	if n == 0 {
		return fmt.Errorf("source archive store: %s of %s vanished under its locks", ref, tenantID)
	}
	return nil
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
		if !sourcearchive.ValidObjectID(row.ObjectID) {
			return fmt.Errorf("source archive store: %s of %s resolves to object %q", ref, tenantID, row.ObjectID)
		}
		out = sourcearchive.Record{
			Archive:   sourcearchive.Archive{Digest: row.Digest, Size: row.SizeBytes},
			Origin:    sourcearchive.Origin(row.Origin),
			CommitSHA: row.CommitSha,
			ObjectID:  row.ObjectID,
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
func (s *PostgresSourceArchiveStore) CollectableDigests(ctx context.Context, unusedSince time.Time, after sourcearchive.Stored, maxDigests int) ([]sourcearchive.Stored, error) {
	rows, err := generated.New().ListCollectableSourceDigests(ctx, db.Generated(s.DB), generated.ListCollectableSourceDigestsParams{
		UnusedSince: timestamptz(unusedSince), AfterTenant: after.TenantID, AfterDigest: after.Digest,
		MaxDigests: int32(min(maxDigests, 1<<20)), //nolint:gosec // bounded above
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

// QueueRemoval deletes every reference of one archive, with their publishes
// in flight, and queues the removal of every object they name, in one
// transaction under the tenant's key share lock and the archive's lock, if the
// archive is still collectable; a tenant already gone collects nothing.
// No object is touched here.
func (s *PostgresSourceArchiveStore) QueueRemoval(ctx context.Context, st sourcearchive.Stored, unusedSince time.Time) (bool, error) {
	deleted := false
	err := s.inTx(ctx, func(tx generated.DBTX) error {
		// The tenant first, as a publish takes it: a team deletion locks the
		// tenant and queues the same objects, so a collection that took only the
		// archive's lock waited on the deletion's queue row while the deletion's
		// cascade waited on the collection's deleted reference. A tenant already
		// gone was queued whole by its deletion; there is nothing to collect.
		if _, err := generated.New().LockTenantForSourcePublication(ctx, tx, st.TenantID); errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return fmt.Errorf("source archive store: lock tenant %s: %w", st.TenantID, err)
		}
		if err := s.lock(ctx, tx, st.TenantID, st.Digest); err != nil {
			return err
		}
		n, err := generated.New().CollectSourceArchive(ctx, tx, generated.CollectSourceArchiveParams{
			TenantID: st.TenantID, Digest: st.Digest, UnusedSince: timestamptz(unusedSince),
		})
		if err != nil {
			return fmt.Errorf("source archive store: collect %s of %s: %w", st.Digest, st.TenantID, err)
		}
		deleted = n > 0
		return nil
	})
	return deleted, err
}

// QueuedRemovals lists at most maxObjects objects whose removal is queued,
// oldest first, across tenants, whether or not the tenant still exists.
func (s *PostgresSourceArchiveStore) QueuedRemovals(ctx context.Context, dueBy time.Time, after sourcearchive.Stored, maxObjects int) ([]sourcearchive.QueuedRemoval, error) {
	// The first page starts after the smallest key: the empty tenant and the nil UUID.
	afterObject := pgtype.UUID{Valid: true}
	if after.ObjectID != "" {
		var err error
		if afterObject, err = uuidOf(after.ObjectID); err != nil {
			return nil, err
		}
	}
	rows, err := generated.New().ListQueuedSourceDeletions(ctx, db.Generated(s.DB), generated.ListQueuedSourceDeletionsParams{
		DueBy: timestamptz(dueBy), AfterTenant: after.TenantID, AfterObject: afterObject,
		MaxObjects: int32(min(maxObjects, 1<<20)), //nolint:gosec // bounded above
	})
	if err != nil {
		return nil, fmt.Errorf("source archive store: list queued removals: %w", err)
	}
	out := make([]sourcearchive.QueuedRemoval, 0, len(rows))
	for _, r := range rows {
		out = append(out, sourcearchive.QueuedRemoval{
			Stored:   sourcearchive.Stored{TenantID: r.TenantID, Digest: r.Digest, ObjectID: r.ObjectID},
			Attempts: int(r.Attempts),
		})
	}
	return out, nil
}

// RecordRemovalFailure counts one failed removal of a queued object, keeps its
// cause and makes it due again at retryAt.
func (s *PostgresSourceArchiveStore) RecordRemovalFailure(ctx context.Context, st sourcearchive.Stored, retryAt time.Time, cause error) error {
	object, err := uuidOf(st.ObjectID)
	if err != nil {
		return err
	}
	if err := generated.New().RecordSourceDeletionFailure(ctx, db.Generated(s.DB), generated.RecordSourceDeletionFailureParams{
		RetryAt: timestamptz(retryAt), Cause: cause.Error(), TenantID: st.TenantID, ObjectID: object,
	}); err != nil {
		return fmt.Errorf("source archive store: record the failed removal of %s: %w", st.Key(), err)
	}
	return nil
}

// ErrQueuedObjectNamed is a queued removal of an object that a reference or a
// publish names. The protocol never queues such an object (an attempt id is
// never reused, and a write reuses only the object of a resolvable reference);
// a removal that finds one keeps the object and the queue row and fails.
var ErrQueuedObjectNamed = errors.New("source archive store: a queued removal names an object still in use")

// FinishRemoval removes one queued object and then its queue row, under the
// archive's lock. When removeObject fails, or the connection is lost while it
// runs, the row stays and a later run removes the object again; a DELETE that
// lands late removes an object nothing names, since nothing names a queued
// object again. A queued object something still names is left with its row
// (ErrQueuedObjectNamed).
func (s *PostgresSourceArchiveStore) FinishRemoval(ctx context.Context, st sourcearchive.Stored, removeObject func(context.Context) error) (bool, error) {
	object, err := uuidOf(st.ObjectID)
	if err != nil {
		return false, err
	}
	q := generated.New()
	removed := false
	err = s.inTx(ctx, func(tx generated.DBTX) error {
		if err := s.lock(ctx, tx, st.TenantID, st.Digest); err != nil {
			return err
		}
		held, err := q.QueuedSourceDeletionHeld(ctx, tx, generated.QueuedSourceDeletionHeldParams{TenantID: st.TenantID, ObjectID: object})
		if err != nil {
			return fmt.Errorf("source archive store: read the removal of %s: %w", st.Key(), err)
		}
		if !held.Queued {
			return nil
		}
		if held.Named == nil {
			return fmt.Errorf("source archive store: read the removal of %s: no answer", st.Key())
		}
		if *held.Named {
			return fmt.Errorf("%w: %s", ErrQueuedObjectNamed, st.Key())
		}
		if err := removeObject(ctx); err != nil {
			return fmt.Errorf("source archive store: remove %s: %w", st.Key(), err)
		}
		if err := q.DeleteQueuedSourceDeletion(ctx, tx, generated.DeleteQueuedSourceDeletionParams{TenantID: st.TenantID, ObjectID: object}); err != nil {
			return fmt.Errorf("source archive store: dequeue the removal of %s: %w", st.Key(), err)
		}
		removed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return removed, nil
}

// PublicationBacklog counts the publishes in flight across tenants.
func (s *PostgresSourceArchiveStore) PublicationBacklog(ctx context.Context) (sourcearchive.Backlog, error) {
	row, err := generated.New().SourcePublicationBacklog(ctx, db.Generated(s.DB))
	if err != nil {
		return sourcearchive.Backlog{}, fmt.Errorf("source archive store: count unfinished publishes: %w", err)
	}
	return sourcearchive.Backlog{Pending: int(row.Pending), Oldest: row.Oldest.Time}, nil
}

// StalePublications lists at most maxRows publishes, across tenants, that
// started before startedBefore and never finished.
func (s *PostgresSourceArchiveStore) StalePublications(ctx context.Context, startedBefore time.Time, afterID string, maxRows int) ([]sourcearchive.Publication, error) {
	after := pgtype.UUID{Valid: true} // the nil UUID, before every id
	if afterID != "" {
		var err error
		if after, err = uuidOf(afterID); err != nil {
			return nil, err
		}
	}
	rows, err := generated.New().ListStaleSourcePublications(ctx, db.Generated(s.DB), generated.ListStaleSourcePublicationsParams{
		StartedBefore: timestamptz(startedBefore), AfterID: after,
		MaxRows: int32(min(maxRows, 1<<20)), //nolint:gosec // bounded above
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
// and the reference it reserved when that still resolves to nothing and no
// other publish of it is in flight. A write of the publish that comes later
// finds it gone and stores nothing; one in progress holds the lock, so the drop
// waits for it and then finds nothing to drop.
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

// UnaccountedObjects returns, of objects, the ones nothing accounts for, in
// one query and without the archives' locks: RemoveOrphan checks each again
// under its lock.
func (s *PostgresSourceArchiveStore) UnaccountedObjects(ctx context.Context, objects []sourcearchive.Stored) ([]sourcearchive.Stored, error) {
	if len(objects) == 0 {
		return nil, nil
	}
	byKey := make(map[string]sourcearchive.Stored, len(objects))
	pairs := make([]string, 0, len(objects))
	for _, o := range objects {
		if strings.Contains(o.TenantID, "/") || !sourcearchive.ValidObjectID(o.ObjectID) {
			return nil, fmt.Errorf("source archive store: %q is not an object of a tenant", o.Key())
		}
		pair := o.TenantID + "/" + o.ObjectID
		byKey[pair] = o
		pairs = append(pairs, pair)
	}
	rows, err := generated.New().UnaccountedSourceObjects(ctx, db.Generated(s.DB), pairs)
	if err != nil {
		return nil, fmt.Errorf("source archive store: account for %d objects: %w", len(objects), err)
	}
	out := make([]sourcearchive.Stored, 0, len(rows))
	for _, r := range rows {
		o, ok := byKey[r.TenantID+"/"+r.ObjectID]
		if !ok {
			return nil, fmt.Errorf("source archive store: the database answered for an object it was not asked about: %s/%s", r.TenantID, r.ObjectID)
		}
		out = append(out, o)
	}
	return out, nil
}

// RemoveOrphan runs removeObject for an object nothing accounts for, under the
// tenant's key share lock and the archive's lock, after checking again that
// nothing does. Nothing names such an object again, so a DELETE that lands
// after a lost connection removes nothing a publish wrote since. A team
// deletion, which locks the tenant and queues its objects, waits for the
// removal to end, so the queue never takes an object being removed here; a
// tenant already gone queued its objects before this check, which sees them.
func (s *PostgresSourceArchiveStore) RemoveOrphan(ctx context.Context, st sourcearchive.Stored, removeObject func(context.Context) error) (bool, error) {
	object, err := uuidOf(st.ObjectID)
	if err != nil {
		return false, err
	}
	removed := false
	err = s.inTx(ctx, func(tx generated.DBTX) error {
		if _, err := generated.New().LockTenantForSourcePublication(ctx, tx, st.TenantID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("source archive store: lock tenant %s: %w", st.TenantID, err)
		}
		if err := s.lock(ctx, tx, st.TenantID, st.Digest); err != nil {
			return err
		}
		accounted, err := generated.New().SourceObjectAccounted(ctx, tx, generated.SourceObjectAccountedParams{TenantID: st.TenantID, ObjectID: object})
		if err != nil {
			return fmt.Errorf("source archive store: account for %s: %w", st.Key(), err)
		}
		if accounted == nil {
			return fmt.Errorf("source archive store: account for %s: no answer", st.Key())
		}
		if *accounted {
			return nil
		}
		if err := removeObject(ctx); err != nil {
			return fmt.Errorf("source archive store: remove the orphan %s: %w", st.Key(), err)
		}
		removed = true
		return nil
	})
	return removed, err
}
