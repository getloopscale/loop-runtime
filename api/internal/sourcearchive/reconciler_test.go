// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcearchive_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// pagedBucket lists its keys page by page and records every page asked for.
type pagedBucket struct {
	keys    []string
	pages   []string // the startAfter of each ListPage
	removed []string
	// uploads are the incomplete multipart uploads, by key, with the time each
	// started; aborted are the keys of the ones aborted; abortErr fails each abort.
	uploads  map[string]time.Time
	aborted  []string
	abortErr error
}

func (b *pagedBucket) ListPage(_ context.Context, _, prefix, startAfter string, maxKeys int) ([]string, error) {
	b.pages = append(b.pages, startAfter)
	sort.Strings(b.keys)
	var page []string
	for _, k := range b.keys {
		if strings.HasPrefix(k, prefix) && k > startAfter && len(page) < maxKeys {
			page = append(page, k)
		}
	}
	return page, nil
}

func (b *pagedBucket) AbortUploads(_ context.Context, _ string, startedBefore time.Time, match func(string) bool) (int, error) {
	keys := make([]string, 0, len(b.uploads))
	for k := range b.uploads {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	n := 0
	for _, k := range keys {
		if !b.uploads[k].Before(startedBefore) || !match(k) {
			continue
		}
		if b.abortErr != nil {
			return n, b.abortErr
		}
		b.aborted = append(b.aborted, k)
		delete(b.uploads, k)
		n++
	}
	return n, nil
}

func (b *pagedBucket) Remove(_ context.Context, _, key string) error {
	b.removed = append(b.removed, key)
	return nil
}

// accountingStore accounts for every object except the orphans, and records
// how it was asked.
type accountingStore struct {
	orphans    map[string]bool // object ids
	batches    [][]sourcearchive.Stored
	rechecked  []string
	backlog    sourcearchive.Backlog
	staleAsked time.Time
	// stale are the unfinished publishes, in id order; failing are the ids
	// whose drop keeps failing; abandoned are the ids dropped.
	stale     []sourcearchive.Publication
	failing   map[string]bool
	abandoned []string
	// removeFailing are the object ids whose removal fails.
	removeFailing map[string]bool
}

func (s *accountingStore) PublicationBacklog(context.Context) (sourcearchive.Backlog, error) {
	return s.backlog, nil
}

func (s *accountingStore) StalePublications(_ context.Context, startedBefore time.Time, afterID string, maxRows int) ([]sourcearchive.Publication, error) {
	s.staleAsked = startedBefore
	var page []sourcearchive.Publication
	for _, p := range s.stale {
		if p.ID > afterID && len(page) < maxRows {
			page = append(page, p)
		}
	}
	return page, nil
}

func (s *accountingStore) AbandonPublication(_ context.Context, p sourcearchive.Publication) error {
	if s.failing[p.ID] {
		return errors.New("connection reset")
	}
	s.abandoned = append(s.abandoned, p.ID)
	s.stale = slices.DeleteFunc(s.stale, func(q sourcearchive.Publication) bool { return q.ID == p.ID })
	return nil
}

func (s *accountingStore) UnaccountedObjects(_ context.Context, objects []sourcearchive.Stored) ([]sourcearchive.Stored, error) {
	s.batches = append(s.batches, objects)
	var out []sourcearchive.Stored
	for _, o := range objects {
		if s.orphans[o.ObjectID] {
			out = append(out, o)
		}
	}
	return out, nil
}

func (s *accountingStore) RemoveOrphan(ctx context.Context, st sourcearchive.Stored, removeObject func(context.Context) error) (bool, error) {
	s.rechecked = append(s.rechecked, st.ObjectID)
	if s.removeFailing[st.ObjectID] {
		return false, errors.New("connection reset")
	}
	return true, removeObject(ctx)
}

func objectID(n int) string {
	return strings.Replace("00000000-0000-4000-8000-00000000000x", "x", string(rune('0'+n)), 1)
}

// The reconciler goes through the bucket one page at a time, accounts for each
// page in one call, checks each candidate again on its own before removing it,
// and reports what it saw.
func TestTheReconcilerSettlesTheBucketOnePageAtATime(t *testing.T) {
	digest := strings.Repeat("a", 64)
	bucket := &pagedBucket{keys: []string{"team-1/cache/not-a-source"}}
	for i := 1; i <= 5; i++ {
		bucket.keys = append(bucket.keys, sourcearchive.ObjectKey("team-1", digest, objectID(i)))
	}
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	sources := &accountingStore{
		orphans: map[string]bool{objectID(2): true, objectID(5): true},
		backlog: sourcearchive.Backlog{Pending: 3, Oldest: now.Add(-90 * time.Minute)},
	}
	examined := testutil.ToFloat64(metrics.SourceReconcileObjectsExamined)
	removedBefore := testutil.ToFloat64(metrics.SourceReconcileOrphansRemoved)
	runs := testutil.CollectAndCount(metrics.SourceReconcileDuration)
	r := &sourcearchive.Reconciler{
		Store: sources, Objects: bucket, Bucket: "b", Batch: 2, Metrics: metrics.SourceReconcile{},
		Now:    func() time.Time { return now },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	removed, err := r.RunOnce(context.Background())

	if err != nil || removed != 2 {
		t.Fatalf("RunOnce = %d, %v; want the 2 orphans removed", removed, err)
	}
	if want := []string{"", bucket.keys[1], bucket.keys[3], bucket.keys[5]}; !equalStrings(bucket.pages, want) {
		t.Errorf("pages asked after %q, want %q", bucket.pages, want)
	}
	if len(sources.batches) != 3 {
		t.Fatalf("accounted in %d calls, want one per page with a source key: %v", len(sources.batches), sources.batches)
	}
	for _, b := range sources.batches {
		if len(b) > 2 {
			t.Errorf("one accounting call carried %d objects, more than a page", len(b))
		}
	}
	if !equalStrings(sources.rechecked, []string{objectID(2), objectID(5)}) {
		t.Errorf("rechecked %v under the lock, want only the two candidates", sources.rechecked)
	}
	if !equalStrings(bucket.removed, []string{
		sourcearchive.ObjectKey("team-1", digest, objectID(2)), sourcearchive.ObjectKey("team-1", digest, objectID(5)),
	}) {
		t.Errorf("removed %v", bucket.removed)
	}
	if !sources.staleAsked.Equal(now.Add(-2 * time.Hour)) {
		t.Errorf("asked for publishes started before %v, want two hours before the reconciler's clock", sources.staleAsked)
	}
	if got := testutil.ToFloat64(metrics.SourceReconcileObjectsExamined) - examined; got != 5 {
		t.Errorf("objects examined grew by %v, want the 5 source keys", got)
	}
	if got := testutil.ToFloat64(metrics.SourceReconcileOrphansRemoved) - removedBefore; got != 2 {
		t.Errorf("orphans removed grew by %v, want 2", got)
	}
	if got := testutil.ToFloat64(metrics.SourcePublicationsPending); got != 3 {
		t.Errorf("pending publishes = %v, want 3", got)
	}
	if got := testutil.ToFloat64(metrics.SourcePublicationOldestAge); got != 90*60 {
		t.Errorf("oldest pending publish age = %v s, want 5400", got)
	}
	if testutil.CollectAndCount(metrics.SourceReconcileDuration) < max(runs, 1) {
		t.Error("the run's duration was not observed")
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// An unfinished publish whose drop keeps failing does not hold back the ones
// after it, even one at a time, and the run reports what it kept.
func TestAStalePublishThatKeepsFailingDoesNotHoldBackTheOthers(t *testing.T) {
	digest := strings.Repeat("a", 64)
	sources := &accountingStore{
		stale: []sourcearchive.Publication{
			{ID: objectID(1), TenantID: "team-1", Ref: "r1", Digest: digest},
			{ID: objectID(2), TenantID: "team-1", Ref: "r2", Digest: digest},
		},
		failing: map[string]bool{objectID(1): true},
	}
	r := &sourcearchive.Reconciler{
		Store: sources, Objects: &pagedBucket{}, Bucket: "b", Batch: 1,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	_, err := r.RunOnce(context.Background())

	if !slices.Equal(sources.abandoned, []string{objectID(2)}) {
		t.Fatalf("abandoned %v, want the publish after the failing one", sources.abandoned)
	}
	if !errors.Is(err, sourcearchive.ErrRunIncomplete) {
		t.Fatalf("RunOnce = %v, want ErrRunIncomplete for the publish it kept", err)
	}
}

// A publish whose process died mid-upload leaves a multipart upload no listing
// of objects shows. The run aborts the source uploads started before the stale
// window, and leaves a recent one, which may still be running, and an upload of
// a key that is not a source object.
func TestARunAbortsTheSourceUploadsAbandonedBeforeTheStaleWindow(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	digest := strings.Repeat("c", 64)
	abandoned := sourcearchive.ObjectKey("team-1", digest, objectID(1))
	running := sourcearchive.ObjectKey("team-1", digest, objectID(2))
	bucket := &pagedBucket{uploads: map[string]time.Time{
		abandoned:                now.Add(-3 * time.Hour),
		running:                  now.Add(-10 * time.Minute),
		"team-1/cache/not-a-src": now.Add(-3 * time.Hour),
	}}
	r := &sourcearchive.Reconciler{
		Store: &accountingStore{orphans: map[string]bool{objectID(1): true, objectID(2): true}}, Objects: bucket, Bucket: "b", StaleAfter: 2 * time.Hour,
		Now:    func() time.Time { return now },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	if _, err := r.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	if !equalStrings(bucket.aborted, []string{abandoned}) {
		t.Fatalf("aborted %q, want only the abandoned source upload %q", bucket.aborted, abandoned)
	}
}

// An upload that cannot be aborted fails the run, so the next one tries again
// and the failure is seen.
// The age of an upload is read on the storage's clock and compared with the
// API's, and an upload may still be running past its window. An upload whose
// publish is still in flight in the database is never aborted, however old it
// looks; once that publish is dropped, its upload is.
func TestARunNeverAbortsTheUploadOfAPublishStillInFlight(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	digest := strings.Repeat("e", 64)
	inFlight := sourcearchive.ObjectKey("team-1", digest, objectID(1))
	dropped := sourcearchive.ObjectKey("team-1", digest, objectID(2))
	bucket := &pagedBucket{uploads: map[string]time.Time{
		inFlight: now.Add(-3 * time.Hour),
		dropped:  now.Add(-3 * time.Hour),
	}}
	// Only the dropped publish's object is accounted for by nothing.
	sources := &accountingStore{orphans: map[string]bool{objectID(2): true}}
	r := &sourcearchive.Reconciler{
		Store: sources, Objects: bucket, Bucket: "b", StaleAfter: 2 * time.Hour,
		Now:    func() time.Time { return now },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	if _, err := r.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	if !equalStrings(bucket.aborted, []string{dropped}) {
		t.Fatalf("aborted %q, want only the upload of the dropped publish %q", bucket.aborted, dropped)
	}
}

func TestARunThatCannotAbortAnUploadIsIncomplete(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	bucket := &pagedBucket{
		uploads:  map[string]time.Time{sourcearchive.ObjectKey("team-1", strings.Repeat("d", 64), objectID(1)): now.Add(-5 * time.Hour)},
		abortErr: errors.New("AccessDenied"),
	}
	r := &sourcearchive.Reconciler{
		Store: &accountingStore{orphans: map[string]bool{objectID(1): true}}, Objects: bucket, Bucket: "b",
		Now:    func() time.Time { return now },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	_, err := r.RunOnce(context.Background())

	if !errors.Is(err, sourcearchive.ErrRunIncomplete) || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("RunOnce error = %v, want ErrRunIncomplete carrying the refusal", err)
	}
}

// An orphan whose removal fails does not hold back the next ones, on its page
// or the pages after it, and the run reports it as incomplete: a run that kept
// an orphan is not a successful one.
func TestAnOrphanThatFailsToGoMakesTheRunIncomplete(t *testing.T) {
	digest := strings.Repeat("a", 64)
	key := func(n int) string { return sourcearchive.ObjectKey("team-1", digest, objectID(n)) }
	bucket := &pagedBucket{keys: []string{key(1), key(2), key(3)}}
	sources := &accountingStore{
		orphans:       map[string]bool{objectID(1): true, objectID(2): true, objectID(3): true},
		removeFailing: map[string]bool{objectID(1): true},
	}
	r := &sourcearchive.Reconciler{
		Store: sources, Objects: bucket, Bucket: "b", Batch: 2,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	removed, err := r.RunOnce(context.Background())

	if removed != 2 || !slices.Equal(bucket.removed, []string{key(2), key(3)}) {
		t.Fatalf("removed %d (%v), want the two orphans after the failing one", removed, bucket.removed)
	}
	if !errors.Is(err, sourcearchive.ErrRunIncomplete) || !strings.Contains(err.Error(), objectID(1)) {
		t.Fatalf("RunOnce = %v, want ErrRunIncomplete naming the orphan it kept", err)
	}
}
