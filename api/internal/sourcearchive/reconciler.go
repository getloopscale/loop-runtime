// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcearchive

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"time"
)

// ReconcileMetrics records what a reconciler run did. The package takes it as
// an interface so that it, and the source-unpack command of the clone-runner
// image, build from the standard library alone.
type ReconcileMetrics interface {
	// RunFinished records one run, its outcome ("ok" or "failed") and duration.
	RunFinished(outcome string, took time.Duration)
	// PublicationBacklog records the unfinished publishes and the age of the oldest.
	PublicationBacklog(pending int, oldest time.Duration)
	// ObjectsExamined records the source objects of one page.
	ObjectsExamined(n int)
	// OrphanRemoved records one object removed because nothing accounted for it.
	OrphanRemoved()
}

type noReconcileMetrics struct{}

func (noReconcileMetrics) RunFinished(string, time.Duration)     {}
func (noReconcileMetrics) PublicationBacklog(int, time.Duration) {}
func (noReconcileMetrics) ObjectsExamined(int)                   {}
func (noReconcileMetrics) OrphanRemoved()                        {}

// Publication is one publish in flight: the attempt a reserve recorded.
type Publication struct {
	ID       string
	TenantID string
	Ref      string
	Digest   string
}

// Backlog is the publishes in flight across tenants.
type Backlog struct {
	Pending int
	// Oldest is when the oldest of them was reserved; meaningless when Pending is 0.
	Oldest time.Time
}

// ReconcileStore is what the reconciler asks of the registry.
type ReconcileStore interface {
	// PublicationBacklog counts the publishes in flight, for the metrics.
	PublicationBacklog(ctx context.Context) (Backlog, error)
	// StalePublications lists, in id order after the id afterID (empty for
	// the first page), at most max publishes that started before startedBefore
	// and never finished, across tenants.
	StalePublications(ctx context.Context, startedBefore time.Time, afterID string, max int) ([]Publication, error)
	// AbandonPublication drops one unfinished publish, under the archive's
	// lock, with the reference it reserved if that never became resolvable.
	AbandonPublication(ctx context.Context, p Publication) error
	// UnaccountedObjects returns, of objects, the ones no reference, publish in
	// flight or queued removal accounts for, without the archives' locks: a
	// first look in one query, which RemoveOrphan repeats under the lock.
	UnaccountedObjects(ctx context.Context, objects []Stored) ([]Stored, error)
	// RemoveOrphan runs removeObject under the archive's lock if, checked again
	// under it, nothing accounts for the object, and reports whether it did.
	RemoveOrphan(ctx context.Context, s Stored, removeObject func(context.Context) error) (bool, error)
}

// ObjectLister lists keys page by page and removes objects; the API's
// S3-compatible client satisfies it.
type ObjectLister interface {
	// ListPage returns at most max keys under prefix that sort after startAfter,
	// in order; fewer than max means the listing is done.
	ListPage(ctx context.Context, bucket, prefix, startAfter string, max int) ([]string, error)
	// AbortUploads aborts the incomplete multipart uploads of bucket that
	// started before startedBefore and whose key match accepts, and returns
	// how many it aborted.
	AbortUploads(ctx context.Context, bucket string, startedBefore time.Time, match func(key string) bool) (int, error)
	ObjectRemover
}

// objectKeyPattern matches ObjectKey: <tenant>/source/sha256/<digest>/<object id>.tar.gz.
var objectKeyPattern = regexp.MustCompile(`^([^/]+)/source/sha256/([0-9a-f]{64})/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\.tar\.gz$`)

// ParseObjectKey returns the object a key names, or false for a key that is not
// a source object.
func ParseObjectKey(key string) (Stored, bool) {
	m := objectKeyPattern.FindStringSubmatch(key)
	if m == nil {
		return Stored{}, false
	}
	return Stored{TenantID: m[1], Digest: m[2], ObjectID: m[3]}, true
}

// Reconciler is the backstop of the publish protocol. The protocol stores an
// object only under its tenant's and its archive's locks, after checking that
// its reservation is still there, and each attempt writes its own object, so a
// team deletion, a collection or a removal cannot reach an object that a later
// publish wrote. What it cannot control is a store request already sent when
// the database connection drops: the object may land after the transaction is
// gone, with nothing naming it. The reconciler finds such objects: it drops
// the publishes unfinished for longer than StaleAfter, then lists the source
// keys of the bucket page by page, the ones of deleted tenants included, and
// removes, under the archive's lock, each object no reference, publish or
// queued removal accounts for. Every object nothing accounts for is removed by
// a later run. StaleAfter only schedules that recovery: a write that resumes
// after its attempt was dropped finds it gone and stores nothing, and a drop
// waits for the archive's lock a write in progress holds.
type Reconciler struct {
	Store      ReconcileStore
	Objects    ObjectLister
	Bucket     string
	StaleAfter time.Duration
	Interval   time.Duration
	// Batch bounds the publishes dropped per run and the keys of one page.
	Batch  int
	Logger *slog.Logger
	Now    func() time.Time
	// Metrics records each run; nil records nothing.
	Metrics ReconcileMetrics
}

// Defaults of a Reconciler field left zero.
const (
	defaultStaleAfter         = 2 * time.Hour
	defaultReconcileInterval  = 6 * time.Hour
	defaultReconcileBatchSize = 1000
)

func (r *Reconciler) metrics() ReconcileMetrics {
	if r.Metrics == nil {
		return noReconcileMetrics{}
	}
	return r.Metrics
}

func (r *Reconciler) settings() (stale, interval time.Duration, batch int, now func() time.Time, logger *slog.Logger) {
	stale, interval, batch, now, logger = r.StaleAfter, r.Interval, r.Batch, r.Now, r.Logger
	if stale <= 0 {
		stale = defaultStaleAfter
	}
	if interval <= 0 {
		interval = defaultReconcileInterval
	}
	if batch <= 0 {
		batch = defaultReconcileBatchSize
	}
	if now == nil {
		now = time.Now
	}
	if logger == nil {
		logger = slog.Default()
	}
	return stale, interval, batch, now, logger
}

// RunOnce abandons one batch of stale publishes, then goes through every
// source key of the bucket, one page at a time, and returns how many orphans
// it removed. A key it cannot settle is left for the next run.
func (r *Reconciler) RunOnce(ctx context.Context) (int, error) {
	started := time.Now()
	m := r.metrics()
	removed, err := r.runOnce(ctx)
	outcome := "ok"
	if err != nil {
		outcome = "failed"
	}
	m.RunFinished(outcome, time.Since(started))
	return removed, err
}

func (r *Reconciler) runOnce(ctx context.Context) (int, error) {
	stale, _, batch, now, logger := r.settings()
	backlog, err := r.Store.PublicationBacklog(ctx)
	if err != nil {
		return 0, fmt.Errorf("source reconciler: count unfinished publishes: %w", err)
	}
	var oldest time.Duration
	if backlog.Pending > 0 {
		oldest = max(now().Sub(backlog.Oldest), 0)
	}
	r.metrics().PublicationBacklog(backlog.Pending, oldest)

	// Every stale publish, a page at a time after the last id of the page
	// before, so one that keeps failing to drop never hides the others.
	var kept []error
	startedBefore := now().Add(-stale)
	for afterID := ""; ; {
		publications, err := r.Store.StalePublications(ctx, startedBefore, afterID, batch)
		if err != nil {
			return 0, fmt.Errorf("source reconciler: list unfinished publishes after %q: %w", afterID, err)
		}
		for _, p := range publications {
			if err := r.Store.AbandonPublication(ctx, p); err != nil {
				logger.Error("source reconciler: unfinished publish kept after a failure", "tenant_id", p.TenantID, "publication_id", p.ID, "error", err)
				kept = append(kept, fmt.Errorf("abandon the publish %s of %s: %w", p.ID, p.TenantID, err))
			}
		}
		if len(publications) < batch {
			break
		}
		afterID = publications[len(publications)-1].ID
	}
	removed, orphansKept, err := r.settleBucket(ctx, batch, logger)
	kept = append(kept, orphansKept...)
	// A publish whose process died mid-upload leaves a multipart upload that
	// no object listing shows and that holds its parts' storage. An upload
	// ends within the upload timeout, so one started before the stale window
	// is abandoned. The age is read on the storage's clock and compared with
	// this one, so it alone does not settle it: an upload whose object a
	// publish in flight (or anything else in the database) still accounts for
	// is kept, whatever its age.
	var accountErrs []error
	abandoned := func(key string) bool {
		st, ok := ParseObjectKey(key)
		if !ok {
			return false
		}
		left, err := r.Store.UnaccountedObjects(ctx, []Stored{st})
		if err != nil {
			accountErrs = append(accountErrs, fmt.Errorf("account for the upload of %s: %w", key, err))
			return false
		}
		return len(left) == 1
	}
	aborted, abortErr := r.Objects.AbortUploads(ctx, r.Bucket, startedBefore, abandoned)
	kept = append(kept, accountErrs...)
	if aborted > 0 {
		logger.Info("source reconciler: aborted abandoned source uploads", "count", aborted)
	}
	if abortErr != nil {
		kept = append(kept, fmt.Errorf("abort the abandoned source uploads of %s: %w", r.Bucket, abortErr))
	}
	if len(kept) > 0 {
		err = errors.Join(err, fmt.Errorf("%w: %d failures left for the next run: %w", ErrRunIncomplete, len(kept), errors.Join(kept...)))
	}
	return removed, err
}

// settleBucket removes the orphans of the bucket, a page at a time. An orphan
// that fails to go is kept for the next run and returned in kept; the pages
// after it are still settled.
func (r *Reconciler) settleBucket(ctx context.Context, batch int, logger *slog.Logger) (removed int, kept []error, err error) {
	after := ""
	for {
		keys, err := r.Objects.ListPage(ctx, r.Bucket, "", after, batch)
		if err != nil {
			return removed, kept, fmt.Errorf("source reconciler: list %s after %q: %w", r.Bucket, after, err)
		}
		n, pageKept, err := r.settlePage(ctx, keys, logger)
		removed += n
		kept = append(kept, pageKept...)
		if err != nil {
			return removed, kept, err
		}
		if len(keys) < batch {
			return removed, kept, nil
		}
		after = keys[len(keys)-1]
	}
}

// settlePage removes the orphans of one page of keys, and returns the ones it
// kept after a failure.
func (r *Reconciler) settlePage(ctx context.Context, keys []string, logger *slog.Logger) (int, []error, error) {
	var objects []Stored
	for _, key := range keys {
		if st, ok := ParseObjectKey(key); ok {
			objects = append(objects, st)
		}
	}
	r.metrics().ObjectsExamined(len(objects))
	if len(objects) == 0 {
		return 0, nil, nil
	}
	candidates, err := r.Store.UnaccountedObjects(ctx, objects)
	if err != nil {
		return 0, nil, fmt.Errorf("source reconciler: account for one page of objects: %w", err)
	}
	removed := 0
	var kept []error
	for _, st := range candidates {
		key := st.Key()
		gone, err := r.Store.RemoveOrphan(ctx, st, func(ctx context.Context) error {
			return r.Objects.Remove(ctx, r.Bucket, key)
		})
		if err != nil {
			logger.Error("source reconciler: orphan kept after a failure", "key", key, "error", err)
			kept = append(kept, fmt.Errorf("remove the orphan %s: %w", key, err))
			continue
		}
		if gone {
			logger.Info("source reconciler: removed an object nothing accounts for", "key", key)
			r.metrics().OrphanRemoved()
			removed++
		}
	}
	return removed, kept, nil
}

// Start runs RunOnce every Interval until ctx ends.
func (r *Reconciler) Start(ctx context.Context) {
	stale, interval, _, _, logger := r.settings()
	logger.Info("source reconciler started", "interval", interval, "stale_after", stale, "bucket", r.Bucket)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if _, err := r.RunOnce(ctx); err != nil {
			logger.Error("source reconciler run failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
