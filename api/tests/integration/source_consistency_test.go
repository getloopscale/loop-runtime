// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	loopruntimedb "github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// A reference resolves only to an object that is stored, and an object is
// removed only after its removal was recorded, so a crash at any step leaves
// either a reference with its object or a removal that the next run finishes.
// Publishing, resolving and collecting take one lock per tenant and digest.

type consistencyFixture struct {
	t             *testing.T
	tenant, other string
	sources       *store.PostgresSourceArchiveStore // the worker pool, as the collector and the webhook path use it
	objects       *dirObjects
}

func newConsistencyFixture(t *testing.T, prefix string) consistencyFixture {
	t.Helper()
	requireTheWorkerRolesOwnPrivileges(t)
	seed := openSeed(t)
	owner, acct := prefix+"-uid", "acct-"+prefix
	f := consistencyFixture{t: t, tenant: "tn-" + prefix + "-a", other: "tn-" + prefix + "-b"}
	forgetSources(t, f.tenant, f.other)
	forgetBuilds(t, f.tenant, f.other)
	projectCapSeed(t, seed, owner, acct, f.tenant, f.other, "starter")
	t.Cleanup(func() {
		forgetBuilds(t, f.tenant, f.other)
		projectCapCleanup(t, seed, owner)
		forgetSources(t, f.tenant, f.other)
	})
	f.sources = &store.PostgresSourceArchiveStore{DB: &loopruntimedb.PgxAdapter{Pool: workerPool(t)}}
	f.objects = &dirObjects{root: t.TempDir()}
	return f
}

// forgetSources removes what a tenant left in the deletion queue, which has no
// foreign key to tenants on purpose.
func forgetSources(t *testing.T, tenants ...string) {
	t.Helper()
	for _, tenant := range tenants {
		if _, err := workerPool(t).Exec(context.Background(), `DELETE FROM source_archive_deletions WHERE tenant_id = $1`, tenant); err != nil {
			t.Fatalf("forget the source deletions of %s: %v", tenant, err)
		}
	}
}

func (f consistencyFixture) record(digest string) sourcearchive.Record {
	return sourcearchive.Record{Archive: sourcearchive.Archive{Digest: digest, Size: 7}, Origin: sourcearchive.OriginUpload, CommitSHA: strings.Repeat("c", 40)}
}

func (f consistencyFixture) storeObject(digest string) func(context.Context) error {
	return func(ctx context.Context) error {
		return f.objects.Upload(ctx, journeyBucket, sourcearchive.ObjectKey(f.tenant, digest), strings.NewReader("archive"))
	}
}

func (f consistencyFixture) queued(t *testing.T, digest string) bool {
	t.Helper()
	var n int
	if err := workerPool(t).QueryRow(context.Background(),
		`SELECT count(*) FROM source_archive_deletions WHERE tenant_id = $1 AND digest = $2`, f.tenant, digest).Scan(&n); err != nil {
		t.Fatalf("read the deletion queue: %v", err)
	}
	return n > 0
}

func (f consistencyFixture) reconciler() *sourcearchive.Reconciler {
	return &sourcearchive.Reconciler{Store: f.sources, Objects: f.objects, Bucket: journeyBucket}
}

func (f consistencyFixture) collector(objects sourcearchive.ObjectRemover) *sourcearchive.Collector {
	return &sourcearchive.Collector{Store: f.sources, Objects: objects, Bucket: journeyBucket, KeepUnused: 7 * 24 * time.Hour}
}

func TestAReferenceResolvesOnlyOnceItsObjectIsStored(t *testing.T) {
	f := newConsistencyFixture(t, "src-publish")
	ctx := context.Background()
	digest := strings.Repeat("a", 64)
	ref := sourcearchive.UploadRef(digest)

	// The object is being stored: the reference does not resolve yet.
	var during error
	err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), func(ctx context.Context) error {
		_, during = f.sources.Lookup(ctx, f.tenant, ref)
		return errors.New("connection reset by peer")
	})
	if err == nil {
		t.Fatal("a publish whose object failed to store succeeded")
	}
	if !errors.Is(during, sourcearchive.ErrNotRecorded) {
		t.Fatalf("the reference resolved while its object was being stored: %v", during)
	}
	// An interrupted publish leaves nothing resolvable and no provenance.
	if _, err := f.sources.Lookup(ctx, f.tenant, ref); !errors.Is(err, sourcearchive.ErrNotRecorded) {
		t.Fatalf("an interrupted publish left a resolvable reference: %v", err)
	}
	if got, err := f.sources.Uploads(ctx, f.tenant, ref); err != nil || len(got) != 0 {
		t.Fatalf("an interrupted publish kept provenance: %+v, %v", got, err)
	}

	// The retry publishes it.
	if err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), f.storeObject(digest)); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got, err := f.sources.Lookup(ctx, f.tenant, ref); err != nil || got.Digest != digest {
		t.Fatalf("after the retry Lookup = %+v, %v", got, err)
	}
	if got, err := f.sources.Uploads(ctx, f.tenant, ref); err != nil || len(got) != 1 {
		t.Fatalf("after the retry the provenance is %+v, %v; want one upload", got, err)
	}
}

// A resolution waits for the lock a collector holds, and then sees what the
// collector left: never a reference to an object that is being removed.
func TestAResolutionWaitsForTheCollectorOfItsArchive(t *testing.T) {
	f := newConsistencyFixture(t, "src-resolve")
	ctx := context.Background()
	digest := strings.Repeat("b", 64)
	ref := sourcearchive.UploadRef(digest)
	if err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), f.storeObject(digest)); err != nil {
		t.Fatal(err)
	}

	tx, err := workerPool(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1 || '/' || $2, 0))`, f.tenant, digest); err != nil {
		t.Fatal(err)
	}
	resolved := make(chan error, 1)
	go func() {
		_, err := f.sources.Lookup(ctx, f.tenant, ref)
		resolved <- err
	}()
	select {
	case err := <-resolved:
		t.Fatalf("Lookup returned (%v) while the collector held the archive's lock", err)
	case <-time.After(500 * time.Millisecond):
	}
	if _, err := tx.Exec(ctx, `DELETE FROM source_archives WHERE tenant_id = $1 AND digest = $2`, f.tenant, digest); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-resolved:
		if !errors.Is(err, sourcearchive.ErrNotRecorded) {
			t.Fatalf("Lookup after the collector deleted the reference = %v, want ErrNotRecorded", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Lookup never returned")
	}
}

// failingRemoverOnce fails its first n removals, after optionally removing the
// object, as a removal that succeeded and then lost its confirmation would.
type failingRemoverOnce struct {
	objects      *dirObjects
	failures     int
	removeFirst  bool
	removalsSeen int
}

func (r *failingRemoverOnce) Remove(ctx context.Context, bucket, key string) error {
	r.removalsSeen++
	if r.failures > 0 {
		r.failures--
		if r.removeFirst {
			if err := r.objects.Remove(ctx, bucket, key); err != nil {
				return err
			}
		}
		return errors.New("the process stopped")
	}
	return r.objects.Remove(ctx, bucket, key)
}

func TestACollectionIsRecordedBeforeTheObjectGoesAndFinishesAfterARestart(t *testing.T) {
	for _, removeFirst := range []bool{false, true} {
		name := "the removal failed"
		if removeFirst {
			name = "the object went and the confirmation was lost"
		}
		t.Run(name, func(t *testing.T) {
			f := newConsistencyFixture(t, "src-intent")
			ctx := context.Background()
			digest := strings.Repeat("c", 64)
			ref := sourcearchive.UploadRef(digest)
			if err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), f.storeObject(digest)); err != nil {
				t.Fatal(err)
			}
			backdate(t, f.tenant, 60*24*time.Hour)

			first := &failingRemoverOnce{objects: f.objects, failures: 1, removeFirst: removeFirst}
			if n, err := f.collector(first).RunOnce(ctx); err != nil || n != 0 {
				t.Fatalf("first run = %d, %v; want nothing confirmed", n, err)
			}
			if !f.queued(t, digest) {
				t.Fatal("the removal was not recorded before the object was removed")
			}
			if _, err := f.sources.Lookup(ctx, f.tenant, ref); !errors.Is(err, sourcearchive.ErrNotRecorded) {
				t.Fatalf("a reference resolves to an object being removed: %v", err)
			}

			// A new collector, as after a restart, finishes the removal.
			if n, err := f.collector(f.objects).RunOnce(ctx); err != nil || n != 1 {
				t.Fatalf("second run = %d, %v; want the removal finished", n, err)
			}
			if f.queued(t, digest) || f.objects.has(journeyBucket, sourcearchive.ObjectKey(f.tenant, digest)) {
				t.Fatal("the recorded removal was not finished")
			}
		})
	}
}

// Publishing an archive whose removal is recorded but not done cancels the
// removal: the object the publish stores is not removed afterwards.
func TestAPublishCancelsAPendingRemovalOfItsArchive(t *testing.T) {
	f := newConsistencyFixture(t, "src-cancel")
	ctx := context.Background()
	digest := strings.Repeat("d", 64)
	ref := sourcearchive.UploadRef(digest)
	if err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), f.storeObject(digest)); err != nil {
		t.Fatal(err)
	}
	backdate(t, f.tenant, 60*24*time.Hour)
	if _, err := f.collector(&failingRemoverOnce{objects: f.objects, failures: 1}).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if !f.queued(t, digest) {
		t.Fatal("no removal recorded")
	}

	if err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), f.storeObject(digest)); err != nil {
		t.Fatalf("publish again: %v", err)
	}
	if f.queued(t, digest) {
		t.Fatal("the publish left the removal of its own archive queued")
	}
	if _, err := f.collector(f.objects).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if !f.objects.has(journeyBucket, sourcearchive.ObjectKey(f.tenant, digest)) {
		t.Fatal("the collector removed an archive published again")
	}
	if _, err := f.sources.Lookup(ctx, f.tenant, ref); err != nil {
		t.Fatalf("the archive published again does not resolve: %v", err)
	}
}

// Deleting a tenant queues the removal of its archives in the same transaction;
// the collector removes them although the tenant and its references are gone.
func TestDeletingATenantQueuesTheRemovalOfItsSources(t *testing.T) {
	f := newConsistencyFixture(t, "src-team")
	ctx := context.Background()
	digests := []string{strings.Repeat("e", 64), strings.Repeat("f", 64)}
	for _, d := range digests {
		if err := f.sources.Publish(ctx, f.tenant, sourcearchive.UploadRef(d), f.record(d), f.storeObject(d)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.NewTenantStoreSqlc(&loopruntimedb.PgxAdapter{Pool: workerPool(t)}).DeleteTenantsFKOrdered(ctx, []string{f.tenant}); err != nil {
		t.Fatalf("delete the tenant: %v", err)
	}
	for _, d := range digests {
		if !f.queued(t, d) {
			t.Fatalf("deleting the tenant did not queue the removal of %s", d)
		}
	}
	if n, err := f.collector(f.objects).RunOnce(ctx); err != nil || n != len(digests) {
		t.Fatalf("collector = %d, %v; want %d removals", n, err, len(digests))
	}
	for _, d := range digests {
		if f.objects.has(journeyBucket, sourcearchive.ObjectKey(f.tenant, d)) || f.queued(t, d) {
			t.Fatalf("the source %s of a deleted tenant is still stored or queued", d)
		}
	}
}

// probePools holds one worker pool per test for the lock probes, which poll.
var probePools sync.Map

// lockWaiters is how many lock requests in the database are waiting.
func lockWaiters(t *testing.T) int {
	t.Helper()
	pool, ok := probePools.Load(t)
	if !ok {
		pool, _ = probePools.LoadOrStore(t, workerPool(t))
		t.Cleanup(func() { probePools.Delete(t) })
	}
	var n int
	if err := pool.(*pgxpool.Pool).QueryRow(context.Background(), `SELECT count(*) FROM pg_locks WHERE NOT granted`).Scan(&n); err != nil {
		t.Fatalf("read pg_locks: %v", err)
	}
	return n
}

// awaitLockWaiters waits until at least n lock requests wait, or done closes.
func awaitLockWaiters(t *testing.T, n int, done <-chan struct{}) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for lockWaiters(t) < n {
		select {
		case <-done:
			return
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("fewer than %d lock requests waited after 10s", n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// orphans are the stored objects of a deleted tenant that no removal is queued
// for: nothing would ever delete them.
func (f consistencyFixture) orphans(t *testing.T, digests ...string) []string {
	t.Helper()
	var out []string
	for _, d := range digests {
		if f.objects.has(journeyBucket, sourcearchive.ObjectKey(f.tenant, d)) && !f.queued(t, d) {
			out = append(out, d)
		}
	}
	return out
}

func (f consistencyFixture) deleteTenant(ctx context.Context) error {
	_, err := store.NewTenantStoreSqlc(&loopruntimedb.PgxAdapter{Pool: workerPool(f.t)}).DeleteTenantsFKOrdered(ctx, []string{f.tenant})
	return err
}

// A publish that reserves its reference while a team deletion runs: the
// deletion has listed the team's archives and waits to delete the team. The
// publish must not end with a stored object that nothing queues.
func TestATeamDeletionAndAPublishThatStartsDuringItLeaveNoOrphan(t *testing.T) {
	f := newConsistencyFixture(t, "src-race-reserve")
	ctx := context.Background()
	digest := strings.Repeat("1", 64)

	// Something else holds the team row, as a concurrent insert does: the deletion
	// runs until it needs the row, then waits.
	holder, err := workerPool(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	if _, err := holder.Exec(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR KEY SHARE`, f.tenant); err != nil {
		t.Fatal(err)
	}
	before := lockWaiters(t)
	deleted := make(chan error, 1)
	go func() { deleted <- f.deleteTenant(ctx) }()
	awaitLockWaiters(t, before+1, nil)

	published := make(chan error, 1)
	go func() {
		published <- f.sources.Publish(ctx, f.tenant, sourcearchive.UploadRef(digest), f.record(digest), f.storeObject(digest))
	}()
	// The publish either waits behind the deletion or finishes; both are allowed.
	done := make(chan struct{})
	go func() {
		select {
		case err := <-published:
			published <- err
		case <-time.After(10 * time.Second):
		}
		close(done)
	}()
	awaitLockWaiters(t, before+2, done)
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; err != nil {
		t.Fatalf("delete the team: %v", err)
	}
	<-done
	select {
	case <-published:
	case <-time.After(10 * time.Second):
		t.Fatal("the publish never ended")
	}
	if left := f.orphans(t, digest); len(left) > 0 {
		t.Fatalf("a publish during the team deletion left %v stored with no removal queued", left)
	}
	f.expireIntents(t)
	if _, err := f.collector(f.objects).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if f.objects.has(journeyBucket, sourcearchive.ObjectKey(f.tenant, digest)) || f.queued(t, digest) {
		t.Fatal("the collector did not finish the removal of the deleted team's source")
	}
}

// started runs fn in a goroutine and returns once it has ended or waits for a
// lock it did not hold before, so a test can put the next step after it.
func started(t *testing.T, fn func() error) chan error {
	t.Helper()
	before := lockWaiters(t)
	done := make(chan error, 1)
	go func() { done <- fn() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case err := <-done:
			done <- err
			return done
		default:
		}
		if lockWaiters(t) > before {
			return done
		}
		if time.Now().After(deadline) {
			t.Fatal("a step neither ended nor waited for a lock within 10s")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ended waits for a step started with started and returns its result.
func ended(t *testing.T, done chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("a step did not end within 20s")
		return nil
	}
}

// gatedStore stores the object only once release closes, after closing storing.
func (f consistencyFixture) gatedStore(digest string) (store func(context.Context) error, storing, release chan struct{}) {
	storing, release = make(chan struct{}), make(chan struct{})
	once := sync.Once{}
	return func(ctx context.Context) error {
		once.Do(func() { close(storing) })
		<-release
		return f.storeObject(digest)(ctx)
	}, storing, release
}

// accountedFor requires, before any clean-up runs, that every stored object of
// the tenant has a reference, a publish in flight or a queued removal: the
// protocol leaves no orphan for the reconciler on its own paths, only after a
// store it no longer controls (a lost connection).
func (f consistencyFixture) accountedFor(t *testing.T, digests ...string) {
	t.Helper()
	for _, d := range digests {
		if !f.objects.has(journeyBucket, sourcearchive.ObjectKey(f.tenant, d)) {
			continue
		}
		var accounted bool
		if err := workerPool(t).QueryRow(context.Background(), `SELECT
			EXISTS (SELECT 1 FROM source_archives WHERE tenant_id = $1 AND digest = $2 AND ready)
			OR EXISTS (SELECT 1 FROM source_publications WHERE tenant_id = $1 AND digest = $2)
			OR EXISTS (SELECT 1 FROM source_archive_deletions WHERE tenant_id = $1 AND digest = $2)`,
			f.tenant, d).Scan(&accounted); err != nil {
			t.Fatal(err)
		}
		if !accounted {
			t.Fatalf("the object %s is stored with no reference, publish or queued removal: only the reconciler would find it", d)
		}
	}
}

// settledWithoutTheTeam lets every window pass and runs the collector and the
// reconciler, then requires that nothing of the deleted team is stored, queued
// or in flight: the guarantee is that an object no reference names is removed by
// a later run, whatever order the steps ran in.
func (f consistencyFixture) settledWithoutTheTeam(t *testing.T, digests ...string) {
	t.Helper()
	ctx := context.Background()
	f.expireIntents(t)
	if _, err := f.collector(f.objects).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reconciler().RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	for _, d := range digests {
		if f.objects.has(journeyBucket, sourcearchive.ObjectKey(f.tenant, d)) {
			t.Fatalf("the object %s of the deleted team is still stored after the collector and the reconciler ran", d)
		}
		if f.queued(t, d) {
			t.Fatalf("the removal of %s is still queued after the collector ran", d)
		}
	}
}

// The publish's window passes before the first collection while its object is
// still being written: the collector must not leave the object behind once the
// write lands.
func TestATeamDeletedWhileAPublishStoresItsObjectLeavesNoOrphan(t *testing.T) {
	f := newConsistencyFixture(t, "src-race-store")
	ctx := context.Background()
	digest := strings.Repeat("2", 64)
	store, storing, release := f.gatedStore(digest)
	published := make(chan error, 1)
	go func() {
		published <- f.sources.Publish(ctx, f.tenant, sourcearchive.UploadRef(digest), f.record(digest), store)
	}()
	<-storing
	deleted := started(t, func() error { return f.deleteTenant(ctx) })
	f.expireIntents(t)
	collected := started(t, func() error { _, err := f.collector(f.objects).RunOnce(ctx); return err })
	close(release)
	_ = ended(t, published) // either outcome is allowed; what it leaves behind is not
	if err := ended(t, deleted); err != nil {
		t.Fatalf("delete the team: %v", err)
	}
	if err := ended(t, collected); err != nil {
		t.Fatal(err)
	}
	f.accountedFor(t, digest)
	f.settledWithoutTheTeam(t, digest)
}

// Two publishes of one archive under two references: the first confirms while
// the second still writes, then the team goes and the collector runs. The
// first's confirmation must not take the second's protection with it.
func TestConcurrentPublishesOfOneArchiveAndATeamDeletionLeaveNoOrphan(t *testing.T) {
	f := newConsistencyFixture(t, "src-race-twin")
	ctx := context.Background()
	digest := strings.Repeat("3", 64)
	store, storing, release := f.gatedStore(digest)
	second := make(chan error, 1)
	go func() {
		second <- f.sources.Publish(ctx, f.tenant, "ref-second", f.record(digest), store)
	}()
	<-storing
	first := started(t, func() error {
		return f.sources.Publish(ctx, f.tenant, "ref-first", f.record(digest), f.storeObject(digest))
	})
	deleted := started(t, func() error { return f.deleteTenant(ctx) })
	collected := started(t, func() error { _, err := f.collector(f.objects).RunOnce(ctx); return err })
	close(release)
	_ = ended(t, second)
	_ = ended(t, first)
	if err := ended(t, deleted); err != nil {
		t.Fatalf("delete the team: %v", err)
	}
	if err := ended(t, collected); err != nil {
		t.Fatal(err)
	}
	f.accountedFor(t, digest)
	f.settledWithoutTheTeam(t, digest)
}

// A publish confirms while a team deletion has listed the team's archives and
// not yet deleted the team: the confirmation must not take the removal the
// deletion counts on.
func TestAConfirmationDuringATeamDeletionLeavesNoOrphan(t *testing.T) {
	f := newConsistencyFixture(t, "src-race-confirm")
	ctx := context.Background()
	digest := strings.Repeat("4", 64)

	// The deletion stops at the subscriptions step, after it queued the sources.
	blocker, err := workerPool(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	if _, err := blocker.Exec(ctx, `SELECT 1 FROM subscriptions WHERE tenant_id = $1 FOR UPDATE`, f.tenant); err != nil {
		t.Fatal(err)
	}
	store, storing, release := f.gatedStore(digest)
	published := make(chan error, 1)
	go func() {
		published <- f.sources.Publish(ctx, f.tenant, sourcearchive.UploadRef(digest), f.record(digest), store)
	}()
	<-storing
	deleted := started(t, func() error { return f.deleteTenant(ctx) })
	close(release)
	publishing := started(t, func() error { return <-published })
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	_ = ended(t, publishing)
	if err := ended(t, deleted); err != nil {
		t.Fatalf("delete the team: %v", err)
	}
	f.accountedFor(t, digest)
	f.settledWithoutTheTeam(t, digest)
}

// The database connection of a publish is lost while its object is written: the
// write may still land after the team is gone and the collector ran. A later
// reconciliation removes it.
func TestAPublishThatLosesItsConnectionDuringTheWriteLeavesNoOrphan(t *testing.T) {
	f := newConsistencyFixture(t, "src-race-conn")
	ctx := context.Background()
	digest := strings.Repeat("5", 64)
	store, storing, release := f.gatedStore(digest)
	published := make(chan error, 1)
	go func() {
		published <- f.sources.Publish(ctx, f.tenant, sourcearchive.UploadRef(digest), f.record(digest), store)
	}()
	<-storing
	// Whatever session holds an archive lock now is the publish's: end it.
	if _, err := workerPool(t).Exec(ctx,
		`SELECT pg_terminate_backend(pid) FROM pg_locks WHERE locktype = 'advisory' AND granted AND pid <> pg_backend_pid()`); err != nil {
		t.Fatalf("end the publish's session: %v", err)
	}
	if err := f.deleteTenant(ctx); err != nil {
		t.Fatalf("delete the team: %v", err)
	}
	if _, err := f.collector(f.objects).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-published; err == nil {
		t.Fatal("a publish that lost its connection reported success")
	}
	f.settledWithoutTheTeam(t, digest)
}

// expireIntents makes every unfinished publish of the tenant older than the
// reconciler's window.
func (f consistencyFixture) expireIntents(t *testing.T) {
	t.Helper()
	if _, err := workerPool(t).Exec(context.Background(),
		`UPDATE source_publications SET created_at = now() - interval '1 day' WHERE tenant_id = $1`, f.tenant); err != nil {
		t.Fatalf("expire the publish windows: %v", err)
	}
}
