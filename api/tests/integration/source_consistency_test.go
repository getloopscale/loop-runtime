// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	loopruntimedb "github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// A reference resolves only to an object that is stored, and an object is
// removed only after its removal was recorded, so a crash at any step leaves
// either a reference with its object or a removal that the next run finishes.
// Every object is written under the id of the attempt that wrote it, so a
// removal, however late it lands, reaches only an object nothing names again.
//
// The tests order concurrent steps with barriers the database reports: each
// actor runs on its own connection, whose backend PID is known, and a step is
// known to wait for another when pg_blocking_pids says so. Time moves through
// the Now of the collector and the reconciler, never by rewriting rows, and a
// lost connection is the termination of the one PID that held it.

const consistencyBytes = "archive"

type consistencyFixture struct {
	t             *testing.T
	tenant, other string
	owner         string                            // the user the fixture seeds; it submits the builds
	sources       *store.PostgresSourceArchiveStore // the worker pool, as the collector and the webhook path use it
	db            *pgxpool.Pool                     // reads and probes of the test itself
	objects       *dirObjects
}

func newConsistencyFixture(t *testing.T, prefix string) consistencyFixture {
	t.Helper()
	requireTheWorkerRolesOwnPrivileges(t)
	seed := openSeed(t)
	owner, acct := prefix+"-uid", "acct-"+prefix
	f := consistencyFixture{t: t, tenant: "tn-" + prefix + "-a", other: "tn-" + prefix + "-b", owner: owner}
	forgetSources(t, f.tenant, f.other)
	forgetBuilds(t, f.tenant, f.other)
	projectCapSeed(t, seed, owner, acct, f.tenant, f.other, "starter")
	t.Cleanup(func() {
		forgetBuilds(t, f.tenant, f.other)
		projectCapCleanup(t, seed, owner)
		forgetSources(t, f.tenant, f.other)
	})
	f.db = workerPool(t)
	f.sources = &store.PostgresSourceArchiveStore{DB: &loopruntimedb.PgxAdapter{Pool: f.db}}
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
	return sourcearchive.Record{Archive: sourcearchive.Archive{Digest: digest, Size: int64(len(consistencyBytes))}, Origin: sourcearchive.OriginUpload, CommitSHA: strings.Repeat("c", 40)}
}

// storeObject writes the archive's bytes under the key the publish names.
func (f consistencyFixture) storeObject() func(context.Context, string) error {
	return func(ctx context.Context, key string) error {
		return f.objects.Upload(ctx, journeyBucket, key, strings.NewReader(consistencyBytes))
	}
}

// countingStore is storeObject that counts its calls.
func (f consistencyFixture) countingStore(calls *atomic.Int32) func(context.Context, string) error {
	return func(ctx context.Context, key string) error {
		calls.Add(1)
		return f.storeObject()(ctx, key)
	}
}

// resolvesIntact requires ref to resolve and its object to hold the archive's bytes.
func (f consistencyFixture) resolvesIntact(t *testing.T, ref string) sourcearchive.Record {
	t.Helper()
	rec, err := f.sources.Lookup(context.Background(), f.tenant, ref)
	if err != nil {
		t.Fatalf("%s does not resolve: %v", ref, err)
	}
	if got := string(f.objects.read(t, journeyBucket, sourcearchive.ObjectKey(f.tenant, rec.Digest, rec.ObjectID))); got != consistencyBytes {
		t.Fatalf("the object %s of %s holds %q", rec.ObjectID, ref, got)
	}
	return rec
}

// queuedObject reports whether the removal of one object is queued.
func (f consistencyFixture) queuedObject(t *testing.T, objectID string) bool {
	t.Helper()
	var queued bool
	if err := f.db.QueryRow(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM source_archive_deletions WHERE tenant_id = $1 AND object_id = $2::uuid)`, f.tenant, objectID).Scan(&queued); err != nil {
		t.Fatalf("read the deletion queue: %v", err)
	}
	return queued
}

// queuedRows counts the queued removals of the tenant.
func (f consistencyFixture) queuedRows(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.db.QueryRow(context.Background(),
		`SELECT count(*) FROM source_archive_deletions WHERE tenant_id = $1`, f.tenant).Scan(&n); err != nil {
		t.Fatalf("read the deletion queue: %v", err)
	}
	return n
}

// tenantObjects lists the stored objects of the tenant.
func (f consistencyFixture) tenantObjects(t *testing.T) []sourcearchive.Stored {
	t.Helper()
	keys, err := f.objects.list(context.Background(), journeyBucket, f.tenant+"/")
	if err != nil {
		t.Fatal(err)
	}
	var out []sourcearchive.Stored
	for _, k := range keys {
		st, ok := sourcearchive.ParseObjectKey(k)
		if !ok {
			t.Fatalf("a stored key is not a source object: %s", k)
		}
		out = append(out, st)
	}
	return out
}

// seedObject stores an object nothing in the database names, as a write that
// landed after its attempt was gone leaves.
func (f consistencyFixture) seedObject(t *testing.T, digest string) sourcearchive.Stored {
	t.Helper()
	st := sourcearchive.Stored{TenantID: f.tenant, Digest: digest, ObjectID: newObjectID(t)}
	if err := f.storeObject()(context.Background(), st.Key()); err != nil {
		t.Fatal(err)
	}
	return st
}

func newObjectID(t *testing.T) string {
	t.Helper()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// collectorAt is a collector whose clock reads at.
func (f consistencyFixture) collectorAt(sources sourcearchive.CollectableStore, objects sourcearchive.ObjectRemover, at time.Time) *sourcearchive.Collector {
	return &sourcearchive.Collector{Store: sources, Objects: objects, Bucket: journeyBucket, KeepUnused: 7 * 24 * time.Hour, Now: func() time.Time { return at }}
}

// reconcilerAt is a reconciler whose clock reads at.
func (f consistencyFixture) reconcilerAt(sources sourcearchive.ReconcileStore, objects sourcearchive.ObjectLister, at time.Time) *sourcearchive.Reconciler {
	return &sourcearchive.Reconciler{Store: sources, Objects: objects, Bucket: journeyBucket, Now: func() time.Time { return at }}
}

// unused is a time at which every archive of the tenant is past the
// collector's window and every unfinished publish past the reconciler's.
func unused() time.Time { return time.Now().Add(60 * 24 * time.Hour) }

// retryDue is a time when every removal that failed at unused() is due again.
func retryDue() time.Time { return unused().Add(48 * time.Hour) }

// stopsBeforeRemoving is a collector's store in a process that stops right
// after it queues its removals: it sees no queued removal to run.
type stopsBeforeRemoving struct {
	sourcearchive.CollectableStore
}

func (stopsBeforeRemoving) QueuedRemovals(context.Context, time.Time, sourcearchive.Stored, int) ([]sourcearchive.QueuedRemoval, error) {
	return nil, nil
}

func (f consistencyFixture) deleteTenantOn(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := store.NewTenantStoreSqlc(&loopruntimedb.PgxAdapter{Pool: pool}).DeleteTenantsFKOrdered(ctx, []string{f.tenant})
	return err
}

// --- sessions with a known PID and the barriers the database reports ---

// session is one database connection with a known backend PID, and a store
// whose every transaction runs on it.
type session struct {
	pool    *pgxpool.Pool
	pid     int32
	sources *store.PostgresSourceArchiveStore
}

func (f consistencyFixture) session(t *testing.T) session {
	t.Helper()
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(seedDBURL())
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns, cfg.MinConns = 1, 0
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var pid int32
	if err := pool.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatalf("open a session: %v", err)
	}
	return session{pool: pool, pid: pid, sources: &store.PostgresSourceArchiveStore{DB: &loopruntimedb.PgxAdapter{Pool: pool}}}
}

// barrierDeadline only turns a hang into a failure; no step relies on it.
const barrierDeadline = 60 * time.Second

// awaitBlockedBy returns once the session waiter waits for a lock the session
// holder holds.
func (f consistencyFixture) awaitBlockedBy(t *testing.T, waiter, holder session) {
	t.Helper()
	deadline := time.Now().Add(barrierDeadline)
	for {
		var blocked bool
		if err := f.db.QueryRow(context.Background(),
			`SELECT $2::int = ANY(pg_blocking_pids($1::int))`, waiter.pid, holder.pid).Scan(&blocked); err != nil {
			t.Fatalf("read pg_blocking_pids: %v", err)
		}
		if blocked {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("session %d never waited for session %d", waiter.pid, holder.pid)
		}
	}
}

// terminate ends one session, as a lost connection does, and returns once the
// server no longer runs it: its transaction is rolled back and its locks free.
func (f consistencyFixture) terminate(t *testing.T, s session) {
	t.Helper()
	ctx := context.Background()
	var ended bool
	if err := f.db.QueryRow(ctx, `SELECT pg_terminate_backend($1)`, s.pid).Scan(&ended); err != nil || !ended {
		t.Fatalf("terminate session %d: %v, %v", s.pid, ended, err)
	}
	deadline := time.Now().Add(barrierDeadline)
	for {
		var running bool
		if err := f.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid = $1)`, s.pid).Scan(&running); err != nil {
			t.Fatal(err)
		}
		if !running {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("session %d still runs after its termination", s.pid)
		}
	}
}

// parkTeamDeletion starts the deletion of the tenant on its own session and
// returns once it waits at the subscriptions step, after it locked the tenant
// and queued its sources. Committing the blocker lets it go on.
func (f consistencyFixture) parkTeamDeletion(t *testing.T) (deletion, blocker session, commitBlocker func(), deleted <-chan error) {
	t.Helper()
	ctx := context.Background()
	blocker, deletion = f.session(t), f.session(t)
	tx, err := blocker.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	if _, err := tx.Exec(ctx, `SELECT 1 FROM subscriptions WHERE tenant_id = $1 FOR UPDATE`, f.tenant); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- f.deleteTenantOn(ctx, deletion.pool) }()
	f.awaitBlockedBy(t, deletion, blocker)
	return deletion, blocker, func() {
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}, done
}

// gate holds a step until opened, and says when the step reached it. A test
// that stops early opens it in its clean-up, so the held step ends and returns
// its connection before the pools close.
type gate struct {
	reached, release chan struct{}
	once, opened     sync.Once
}

func newGate(t *testing.T) *gate {
	g := &gate{reached: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(g.open)
	return g
}

func (g *gate) pass() {
	g.once.Do(func() { close(g.reached) })
	<-g.release
}

func (g *gate) open() { g.opened.Do(func() { close(g.release) }) }

// awaitReached returns once the held step reached the gate.
func (g *gate) awaitReached(t *testing.T) {
	t.Helper()
	select {
	case <-g.reached:
	case <-time.After(barrierDeadline):
		t.Fatal("the step never reached its gate")
	}
}

// gatedStore stores the object once the gate opens.
func (f consistencyFixture) gatedStore(g *gate) func(context.Context, string) error {
	return func(ctx context.Context, key string) error {
		g.pass()
		return f.storeObject()(ctx, key)
	}
}

// gatedObjects holds the removal of one key at its gate, then lands it
// whatever happened to the session that asked for it: a DELETE in flight.
type gatedObjects struct {
	*dirObjects
	key    string
	gate   *gate
	landed chan struct{}
	once   sync.Once
}

func (g *gatedObjects) Remove(ctx context.Context, bucket, key string) error {
	if key != g.key {
		return g.dirObjects.Remove(ctx, bucket, key)
	}
	g.gate.pass()
	err := g.dirObjects.Remove(context.Background(), bucket, key)
	g.once.Do(func() { close(g.landed) })
	return err
}

func (f consistencyFixture) gatedRemoval(t *testing.T, key string) *gatedObjects {
	return &gatedObjects{dirObjects: f.objects, key: key, gate: newGate(t), landed: make(chan struct{})}
}

// failingRemoverOnce fails its first n removals, after optionally removing the
// object, as a removal that succeeded and then lost its confirmation would.
type failingRemoverOnce struct {
	objects     *dirObjects
	failures    int
	removeFirst bool
}

func (r *failingRemoverOnce) Remove(ctx context.Context, bucket, key string) error {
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

// queueRemovalOf publishes ref and has the collector queue the removal of its
// object without removing it, as a collector that stopped after queueing does.
func (f consistencyFixture) queueRemovalOf(t *testing.T, ref, digest string) sourcearchive.Record {
	t.Helper()
	ctx := context.Background()
	if err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), f.storeObject()); err != nil {
		t.Fatal(err)
	}
	rec := f.resolvesIntact(t, ref)
	// The process stops after the queue commits and before any removal runs.
	if _, err := f.collectorAt(stopsBeforeRemoving{f.sources}, f.objects, unused()).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if !f.queuedObject(t, rec.ObjectID) {
		t.Fatal("the collector queued no removal")
	}
	return rec
}

// accountedFor requires that every stored object of the tenant has a
// reference, a publish in flight or a queued removal naming it: the protocol
// leaves nothing for the reconciler on its own paths, only after a store it no
// longer controls (a lost connection).
func (f consistencyFixture) accountedFor(t *testing.T) {
	t.Helper()
	for _, st := range f.tenantObjects(t) {
		var accounted bool
		if err := f.db.QueryRow(context.Background(), `SELECT
			EXISTS (SELECT 1 FROM source_archives WHERE tenant_id = $1 AND object_id = $2::uuid)
			OR EXISTS (SELECT 1 FROM source_publications WHERE tenant_id = $1 AND publication_id = $2::uuid)
			OR EXISTS (SELECT 1 FROM source_archive_deletions WHERE tenant_id = $1 AND object_id = $2::uuid)`,
			f.tenant, st.ObjectID).Scan(&accounted); err != nil {
			t.Fatal(err)
		}
		if !accounted {
			t.Fatalf("the object %s is stored with no reference, publish or queued removal: only the reconciler would find it", st.Key())
		}
	}
}

// settledWithoutTheTeam runs the collector and the reconciler with every
// window past, then requires that nothing of the deleted team is stored or
// queued: an object no reference names is removed by a later run, whatever
// order the steps ran in.
func (f consistencyFixture) settledWithoutTheTeam(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.collectorAt(f.sources, f.objects, retryDue()).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reconcilerAt(f.sources, f.objects, unused()).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if left := f.tenantObjects(t); len(left) > 0 {
		t.Fatalf("objects of the deleted team are still stored after the collector and the reconciler ran: %v", left)
	}
	if n := f.queuedRows(t); n > 0 {
		t.Fatalf("%d removals of the deleted team are still queued after the collector ran", n)
	}
}

// --- publishing and resolving ---

func TestAReferenceResolvesOnlyOnceItsObjectIsStored(t *testing.T) {
	f := newConsistencyFixture(t, "src-publish")
	ctx := context.Background()
	digest := strings.Repeat("a", 64)
	ref := sourcearchive.UploadRef(digest)

	// The object is being stored: the reference does not resolve yet.
	var during error
	err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), func(ctx context.Context, _ string) error {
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
	if err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), f.storeObject()); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got := f.resolvesIntact(t, ref); got.Digest != digest {
		t.Fatalf("after the retry the reference resolves to %+v", got)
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
	if err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), f.storeObject()); err != nil {
		t.Fatal(err)
	}

	// The collector's own QueueRemoval holds the archive's lock and is held at
	// its delete of the reference by a row lock another session takes first.
	blocker, collector, resolver := f.session(t), f.session(t), f.session(t)
	tx, err := blocker.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM source_archives WHERE tenant_id = $1 AND digest = $2 FOR UPDATE`, f.tenant, digest); err != nil {
		t.Fatal(err)
	}
	queued := make(chan error, 1)
	go func() {
		ok, err := collector.sources.QueueRemoval(ctx, sourcearchive.Stored{TenantID: f.tenant, Digest: digest}, unused())
		if err == nil && !ok {
			err = errors.New("QueueRemoval collected nothing")
		}
		queued <- err
	}()
	f.awaitBlockedBy(t, collector, blocker)
	resolved := make(chan error, 1)
	go func() {
		_, err := resolver.sources.Lookup(ctx, f.tenant, ref)
		resolved <- err
	}()
	f.awaitBlockedBy(t, resolver, collector)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-queued; err != nil {
		t.Fatalf("QueueRemoval = %v", err)
	}
	if err := <-resolved; !errors.Is(err, sourcearchive.ErrNotRecorded) {
		t.Fatalf("Lookup after the collector deleted the reference = %v, want ErrNotRecorded", err)
	}
}

// Two references of one archive resolve to one object: a publish of a second
// reference reuses the object the first resolves to and stores nothing.
func TestASecondReferenceOfAnArchiveReusesItsObject(t *testing.T) {
	f := newConsistencyFixture(t, "src-reuse")
	ctx := context.Background()
	digest := strings.Repeat("9", 64)
	if err := f.sources.Publish(ctx, f.tenant, "ref-first", f.record(digest), f.storeObject()); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	if err := f.sources.Publish(ctx, f.tenant, "ref-second", f.record(digest), f.countingStore(&calls)); err != nil {
		t.Fatal(err)
	}
	first, second := f.resolvesIntact(t, "ref-first"), f.resolvesIntact(t, "ref-second")
	if calls.Load() != 0 || first.ObjectID != second.ObjectID {
		t.Fatalf("the second reference stored %d objects and resolves to %s, the first to %s", calls.Load(), second.ObjectID, first.ObjectID)
	}
}

// --- collecting ---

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
			if err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), f.storeObject()); err != nil {
				t.Fatal(err)
			}
			rec := f.resolvesIntact(t, ref)

			first := &failingRemoverOnce{objects: f.objects, failures: 1, removeFirst: removeFirst}
			if n, err := f.collectorAt(f.sources, first, unused()).RunOnce(ctx); !errors.Is(err, sourcearchive.ErrRunIncomplete) || n != 0 {
				t.Fatalf("first run = %d, %v; want nothing confirmed", n, err)
			}
			if !f.queuedObject(t, rec.ObjectID) {
				t.Fatal("the removal was not recorded before the object was removed")
			}
			if _, err := f.sources.Lookup(ctx, f.tenant, ref); !errors.Is(err, sourcearchive.ErrNotRecorded) {
				t.Fatalf("a reference resolves to an object being removed: %v", err)
			}

			// A new collector, as after a restart and once the retry is due,
			// finishes the removal.
			if n, err := f.collectorAt(f.sources, f.objects, retryDue()).RunOnce(ctx); err != nil || n != 1 {
				t.Fatalf("second run = %d, %v; want the removal finished", n, err)
			}
			if f.queuedObject(t, rec.ObjectID) || f.objects.has(journeyBucket, sourcearchive.ObjectKey(f.tenant, digest, rec.ObjectID)) {
				t.Fatal("the recorded removal was not finished")
			}
		})
	}
}

// Publishing an archive whose removal is queued writes another object: the
// queued removal goes on, and reaches only the object it queued.
func TestARepublishWhileARemovalIsQueuedWritesAnotherObject(t *testing.T) {
	f := newConsistencyFixture(t, "src-republish")
	ctx := context.Background()
	digest := strings.Repeat("d", 64)
	ref := sourcearchive.UploadRef(digest)
	old := f.queueRemovalOf(t, ref, digest)

	if err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), f.storeObject()); err != nil {
		t.Fatalf("publish again: %v", err)
	}
	again := f.resolvesIntact(t, ref)
	if again.ObjectID == old.ObjectID {
		t.Fatalf("the publish wrote the object whose removal is queued, %s", old.ObjectID)
	}
	if !f.queuedObject(t, old.ObjectID) {
		t.Fatal("the publish took the queued removal of the old object")
	}
	if _, err := f.collectorAt(f.sources, f.objects, time.Now()).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if f.objects.has(journeyBucket, sourcearchive.ObjectKey(f.tenant, digest, old.ObjectID)) || f.queuedObject(t, old.ObjectID) {
		t.Fatal("the queued removal of the old object did not finish")
	}
	f.resolvesIntact(t, ref)
}

// Deleting a tenant queues the removal of its objects in the same transaction;
// the collector removes them although the tenant and its references are gone.
func TestDeletingATenantQueuesTheRemovalOfItsSources(t *testing.T) {
	f := newConsistencyFixture(t, "src-team")
	ctx := context.Background()
	var objects []string
	for _, d := range []string{strings.Repeat("e", 64), strings.Repeat("f", 64)} {
		if err := f.sources.Publish(ctx, f.tenant, sourcearchive.UploadRef(d), f.record(d), f.storeObject()); err != nil {
			t.Fatal(err)
		}
		objects = append(objects, f.resolvesIntact(t, sourcearchive.UploadRef(d)).ObjectID)
	}
	if err := f.deleteTenantOn(ctx, f.db); err != nil {
		t.Fatalf("delete the tenant: %v", err)
	}
	for _, o := range objects {
		if !f.queuedObject(t, o) {
			t.Fatalf("deleting the tenant did not queue the removal of %s", o)
		}
	}
	if n, err := f.collectorAt(f.sources, f.objects, time.Now()).RunOnce(ctx); err != nil || n != len(objects) {
		t.Fatalf("collector = %d, %v; want %d removals", n, err, len(objects))
	}
	if left := f.tenantObjects(t); len(left) > 0 || f.queuedRows(t) > 0 {
		t.Fatalf("the sources of a deleted tenant are still stored (%v) or queued", left)
	}
}

// --- a DELETE in flight when its session is lost ---

// The collector's removal of an object is in flight when its connection is
// lost; the reference is published again and confirmed before the old DELETE
// lands. The DELETE names the object it was queued for, never the one the
// republish wrote.
func TestALateRemovalOfTheCollectorNeverReachesARepublishedObject(t *testing.T) {
	f := newConsistencyFixture(t, "src-late-finish")
	ctx := context.Background()
	digest := strings.Repeat("7", 64)
	ref := sourcearchive.UploadRef(digest)
	if err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), f.storeObject()); err != nil {
		t.Fatal(err)
	}
	old := f.resolvesIntact(t, ref)

	collector := f.session(t)
	removal := f.gatedRemoval(t, sourcearchive.ObjectKey(f.tenant, digest, old.ObjectID))
	collected := make(chan struct{})
	go func() {
		defer close(collected)
		_, _ = f.collectorAt(collector.sources, removal, unused()).RunOnce(ctx) // its session is terminated below
	}()
	removal.gate.awaitReached(t) // FinishRemoval holds the archive's lock and its DELETE is in flight
	f.terminate(t, collector)

	if err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), f.storeObject()); err != nil {
		t.Fatalf("publish again after the collector's session was lost: %v", err)
	}
	again := f.resolvesIntact(t, ref)
	removal.gate.open()
	<-removal.landed
	<-collected

	if got := f.resolvesIntact(t, ref); got.ObjectID != again.ObjectID {
		t.Fatalf("the reference moved from %s to %s", again.ObjectID, got.ObjectID)
	}
	if f.objects.has(journeyBucket, sourcearchive.ObjectKey(f.tenant, digest, old.ObjectID)) {
		t.Fatal("the late DELETE did not land on the object it was queued for")
	}
	// The queue row the lost session could not delete is finished by the run
	// after its retry is due (the failure was recorded on a new connection),
	// with a window that keeps the reference published since.
	later := f.collectorAt(f.sources, f.objects, retryDue())
	later.KeepUnused = 365 * 24 * time.Hour
	if _, err := later.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if f.queuedObject(t, old.ObjectID) {
		t.Fatal("the removal of the old object stayed queued")
	}
	f.resolvesIntact(t, ref)
}

// The reconciler's removal of an orphan of an archive is in flight when its
// connection is lost; a reference of that archive is published and confirmed
// before the old DELETE lands, which reaches only the orphan.
func TestALateRemovalOfTheReconcilerNeverReachesARepublishedObject(t *testing.T) {
	f := newConsistencyFixture(t, "src-late-orphan")
	ctx := context.Background()
	digest := strings.Repeat("8", 64)
	ref := sourcearchive.UploadRef(digest)
	orphan := f.seedObject(t, digest)

	reconciler := f.session(t)
	removal := f.gatedRemoval(t, orphan.Key())
	reconciled := make(chan struct{})
	go func() {
		defer close(reconciled)
		_, _ = f.reconcilerAt(reconciler.sources, removal, time.Now()).RunOnce(ctx) // its session is terminated below
	}()
	removal.gate.awaitReached(t) // RemoveOrphan holds the archive's lock and its DELETE is in flight
	f.terminate(t, reconciler)

	if err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), f.storeObject()); err != nil {
		t.Fatalf("publish after the reconciler's session was lost: %v", err)
	}
	published := f.resolvesIntact(t, ref)
	removal.gate.open()
	<-removal.landed
	<-reconciled

	if got := f.resolvesIntact(t, ref); got.ObjectID != published.ObjectID {
		t.Fatalf("the reference moved from %s to %s", published.ObjectID, got.ObjectID)
	}
	if f.objects.has(journeyBucket, orphan.Key()) {
		t.Fatal("the late DELETE did not land on the orphan")
	}
}

// --- a queued removal and a publish in flight ---

// An object is queued for removal; its reference is reserved again and a team
// deletion parks after queueing the team's sources; the queued removal
// finishes in the middle. Every object stays accounted for, and the deletion
// and the collector leave nothing behind.
func TestARemovalFinishedWhileAPublishIsPendingLeavesNoOrphan(t *testing.T) {
	f := newConsistencyFixture(t, "src-pending")
	ctx := context.Background()
	digest := strings.Repeat("6", 64)
	ref := sourcearchive.UploadRef(digest)
	old := f.queueRemovalOf(t, ref, digest)
	publication, err := f.sources.Reserve(ctx, f.tenant, ref, f.record(digest))
	if err != nil {
		t.Fatal(err)
	}
	_, _, commitBlocker, deleted := f.parkTeamDeletion(t)

	if _, err := f.collectorAt(f.sources, f.objects, time.Now()).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if f.objects.has(journeyBucket, sourcearchive.ObjectKey(f.tenant, digest, old.ObjectID)) || f.queuedObject(t, old.ObjectID) {
		t.Fatal("the queued removal did not finish while the publish was pending")
	}
	f.accountedFor(t)

	commitBlocker()
	if err := <-deleted; err != nil {
		t.Fatalf("delete the team: %v", err)
	}
	var calls atomic.Int32
	if err := f.sources.Write(ctx, f.tenant, ref, publication, f.record(digest), f.countingStore(&calls)); !errors.Is(err, store.ErrPublicationAbandoned) || calls.Load() != 0 {
		t.Fatalf("the write of a deleted team = %v after %d stores, want ErrPublicationAbandoned and none", err, calls.Load())
	}
	f.accountedFor(t)
	f.settledWithoutTheTeam(t)
}

// --- a team deletion and a write ---

// A removal is queued, the reference is reserved again, and the team deletion
// parks after it locked the tenant. The write waits for the deletion, then
// finds the tenant gone: it stores nothing and the queued removal stays.
func TestAWriteBehindATeamDeletionStoresNothingAndKeepsTheQueue(t *testing.T) {
	f := newConsistencyFixture(t, "src-write-queue")
	ctx := context.Background()
	digest := strings.Repeat("5", 64)
	ref := sourcearchive.UploadRef(digest)
	old := f.queueRemovalOf(t, ref, digest)
	publication, err := f.sources.Reserve(ctx, f.tenant, ref, f.record(digest))
	if err != nil {
		t.Fatal(err)
	}
	deletion, _, commitBlocker, deleted := f.parkTeamDeletion(t)

	writer := f.session(t)
	var calls atomic.Int32
	written := make(chan error, 1)
	go func() {
		written <- writer.sources.Write(ctx, f.tenant, ref, publication, f.record(digest), f.countingStore(&calls))
	}()
	f.awaitBlockedBy(t, writer, deletion)
	commitBlocker()
	if err := <-deleted; err != nil {
		t.Fatalf("delete the team: %v", err)
	}
	if err := <-written; !errors.Is(err, store.ErrPublicationAbandoned) {
		t.Fatalf("the write behind the team deletion = %v, want ErrPublicationAbandoned", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("the write behind the team deletion stored %d objects", calls.Load())
	}
	if !f.queuedObject(t, old.ObjectID) || !f.queuedObject(t, publication) {
		t.Fatal("the queued removal of the old object or of the attempt's key is gone")
	}
	f.accountedFor(t)
	f.settledWithoutTheTeam(t)
}

// The team deletion parks before the write starts: the write waits for it and
// never reaches its store step.
func TestAWriteBehindAParkedTeamDeletionNeverReachesItsStore(t *testing.T) {
	f := newConsistencyFixture(t, "src-write-parked")
	ctx := context.Background()
	digest := strings.Repeat("4", 64)
	ref := sourcearchive.UploadRef(digest)
	publication, err := f.sources.Reserve(ctx, f.tenant, ref, f.record(digest))
	if err != nil {
		t.Fatal(err)
	}
	deletion, _, commitBlocker, deleted := f.parkTeamDeletion(t)

	writer := f.session(t)
	var calls atomic.Int32
	written := make(chan error, 1)
	go func() {
		written <- writer.sources.Write(ctx, f.tenant, ref, publication, f.record(digest), f.countingStore(&calls))
	}()
	f.awaitBlockedBy(t, writer, deletion)
	commitBlocker()
	if err := <-deleted; err != nil {
		t.Fatalf("delete the team: %v", err)
	}
	if err := <-written; !errors.Is(err, store.ErrPublicationAbandoned) || calls.Load() != 0 {
		t.Fatalf("the write = %v after %d store calls, want ErrPublicationAbandoned and none", err, calls.Load())
	}
	f.accountedFor(t)
	f.settledWithoutTheTeam(t)
}

// While a write stores its object it holds the tenant's key share lock, which
// a team deletion's update lock cannot take, and the archive's lock.
func TestAWriteHoldsTheTenantAndArchiveLocksWhileItStores(t *testing.T) {
	f := newConsistencyFixture(t, "src-write-locks")
	ctx := context.Background()
	digest := strings.Repeat("3", 64)
	ref := sourcearchive.UploadRef(digest)
	probed := false
	err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), func(ctx context.Context, key string) error {
		probed = true
		tx, err := f.db.Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		var pgErr *pgconn.PgError
		_, err = tx.Exec(ctx, `SELECT id FROM tenants WHERE id = $1 FOR UPDATE NOWAIT`, f.tenant)
		if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
			t.Errorf("a team deletion's lock on the tenant during the store = %v, want SQLSTATE 55P03", err)
		}
		_ = tx.Rollback(ctx)
		var took bool
		if err := f.db.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1::text || '/' || $2::text, 0))`, f.tenant, digest).Scan(&took); err != nil {
			return err
		}
		if took {
			t.Error("the archive's lock was free while the write stored its object")
		}
		return f.storeObject()(ctx, key)
	})
	if err != nil || !probed {
		t.Fatalf("Publish = %v, store step reached: %v", err, probed)
	}
	f.resolvesIntact(t, ref)
}

// --- team deletions racing publishes ---

// The team goes while a write stores its object, and the collector runs with
// the publish's window past: nothing is left behind once the write lands.
func TestATeamDeletedWhileAPublishStoresItsObjectLeavesNoOrphan(t *testing.T) {
	f := newConsistencyFixture(t, "src-race-store")
	ctx := context.Background()
	digest := strings.Repeat("2", 64)
	writer, deletion, collector := f.session(t), f.session(t), f.session(t)
	g := newGate(t)
	published := make(chan error, 1)
	go func() {
		published <- writer.sources.Publish(ctx, f.tenant, sourcearchive.UploadRef(digest), f.record(digest), f.gatedStore(g))
	}()
	g.awaitReached(t)
	deleted := make(chan error, 1)
	go func() { deleted <- f.deleteTenantOn(ctx, deletion.pool) }()
	f.awaitBlockedBy(t, deletion, writer)
	collected := make(chan error, 1)
	go func() { _, err := f.collectorAt(collector.sources, f.objects, unused()).RunOnce(ctx); collected <- err }()
	f.awaitBlockedBy(t, collector, writer)
	g.open()
	if err := <-published; err != nil {
		t.Fatalf("the publish that held its locks = %v", err)
	}
	if err := <-deleted; err != nil {
		t.Fatalf("delete the team: %v", err)
	}
	if err := <-collected; err != nil {
		t.Fatal(err)
	}
	f.accountedFor(t)
	f.settledWithoutTheTeam(t)
}

// Two publishes of one archive under two references: the second waits behind
// the first, which stores, while the team goes and the collector runs.
func TestConcurrentPublishesOfOneArchiveAndATeamDeletionLeaveNoOrphan(t *testing.T) {
	f := newConsistencyFixture(t, "src-race-twin")
	ctx := context.Background()
	digest := strings.Repeat("1", 64)
	first, second, deletion, collector := f.session(t), f.session(t), f.session(t), f.session(t)
	g := newGate(t)
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- first.sources.Publish(ctx, f.tenant, "ref-first", f.record(digest), f.gatedStore(g))
	}()
	g.awaitReached(t)
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- second.sources.Publish(ctx, f.tenant, "ref-second", f.record(digest), f.storeObject())
	}()
	f.awaitBlockedBy(t, second, first)
	deleted := make(chan error, 1)
	go func() { deleted <- f.deleteTenantOn(ctx, deletion.pool) }()
	f.awaitBlockedBy(t, deletion, first)
	collected := make(chan error, 1)
	go func() { _, err := f.collectorAt(collector.sources, f.objects, unused()).RunOnce(ctx); collected <- err }()
	f.awaitBlockedBy(t, collector, first)
	g.open()
	if err := <-firstDone; err != nil {
		t.Fatalf("the first publish = %v", err)
	}
	// The second publish ran before the deletion or behind it: it either
	// succeeded or found the team gone and stored nothing. Any other error is
	// a failure of its own.
	if err := <-secondDone; err != nil && !errors.Is(err, store.ErrPublicationAbandoned) {
		t.Fatalf("the second publish = %v, want success or ErrPublicationAbandoned", err)
	}
	if err := <-deleted; err != nil {
		t.Fatalf("delete the team: %v", err)
	}
	if err := <-collected; err != nil {
		t.Fatal(err)
	}
	f.accountedFor(t)
	f.settledWithoutTheTeam(t)
}

// A publish confirms while a team deletion waits for it, and the deletion then
// parks at the subscriptions step: the confirmation does not take the removal
// the deletion queues.
func TestAConfirmationDuringATeamDeletionLeavesNoOrphan(t *testing.T) {
	f := newConsistencyFixture(t, "src-race-confirm")
	ctx := context.Background()
	digest := strings.Repeat("0", 64)
	blocker, writer, deletion := f.session(t), f.session(t), f.session(t)
	tx, err := blocker.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM subscriptions WHERE tenant_id = $1 FOR UPDATE`, f.tenant); err != nil {
		t.Fatal(err)
	}
	g := newGate(t)
	published := make(chan error, 1)
	go func() {
		published <- writer.sources.Publish(ctx, f.tenant, sourcearchive.UploadRef(digest), f.record(digest), f.gatedStore(g))
	}()
	g.awaitReached(t)
	deleted := make(chan error, 1)
	go func() { deleted <- f.deleteTenantOn(ctx, deletion.pool) }()
	f.awaitBlockedBy(t, deletion, writer)
	g.open()
	if err := <-published; err != nil {
		t.Fatalf("the publish = %v", err)
	}
	f.awaitBlockedBy(t, deletion, blocker)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; err != nil {
		t.Fatalf("delete the team: %v", err)
	}
	f.accountedFor(t)
	f.settledWithoutTheTeam(t)
}

// The connection of a publish is lost while its object is written: the write
// lands after the team is gone and the collector ran. A later reconciliation
// removes it.
func TestAPublishThatLosesItsConnectionDuringTheWriteLeavesNoOrphan(t *testing.T) {
	f := newConsistencyFixture(t, "src-race-conn")
	ctx := context.Background()
	digest := strings.Repeat("e", 63) + "0"
	writer := f.session(t)
	g := newGate(t)
	published := make(chan error, 1)
	go func() {
		published <- writer.sources.Publish(ctx, f.tenant, sourcearchive.UploadRef(digest), f.record(digest), f.gatedStore(g))
	}()
	g.awaitReached(t)
	f.terminate(t, writer)
	if err := f.deleteTenantOn(ctx, f.db); err != nil {
		t.Fatalf("delete the team: %v", err)
	}
	if _, err := f.collectorAt(f.sources, f.objects, time.Now()).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	g.open()
	if err := <-published; err == nil {
		t.Fatal("a publish that lost its connection reported success")
	}
	// The PUT landed after its transaction was gone: the object is stored and
	// nothing in the database accounts for it, and the collector, which works
	// from the database, leaves it. Only the reconciler finds it.
	late := f.tenantObjects(t)
	if len(late) != 1 {
		t.Fatalf("stored objects after the late PUT = %v, want the one it wrote", late)
	}
	unaccounted, err := f.sources.UnaccountedObjects(ctx, late)
	if err != nil || len(unaccounted) != 1 {
		t.Fatalf("UnaccountedObjects = %v, %v; want the late object", unaccounted, err)
	}
	if _, err := f.collectorAt(f.sources, f.objects, retryDue()).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if left := f.tenantObjects(t); len(left) != 1 {
		t.Fatalf("the collector reached the late object: stored %v", left)
	}
	if removed, err := f.reconcilerAt(f.sources, f.objects, unused()).RunOnce(ctx); err != nil || removed != 1 {
		t.Fatalf("reconciler RunOnce = %d, %v; want the late object removed", removed, err)
	}
	f.settledWithoutTheTeam(t)
}

// A publish whose process dies right after its reservation, before its write
// starts, never reaches the store. Its reference does not resolve, and once
// the attempt is past the stale window the reconciler drops it with the
// reference it alone was on: nothing is stored, queued or left reserved.
func TestAPublishThatDiesRightAfterItsReservationLeavesNothing(t *testing.T) {
	f := newConsistencyFixture(t, "src-reserve-dies")
	ctx := context.Background()
	digest := strings.Repeat("3", 63) + "1"
	ref := sourcearchive.UploadRef(digest)
	if _, err := f.sources.Reserve(ctx, f.tenant, ref, f.record(digest)); err != nil {
		t.Fatal(err)
	}
	// The process stops here: no Write, so no store callback is entered.
	if _, err := f.sources.Lookup(ctx, f.tenant, ref); !errors.Is(err, sourcearchive.ErrNotRecorded) {
		t.Fatalf("Lookup of a reservation with no write = %v, want ErrNotRecorded", err)
	}

	if _, err := f.reconcilerAt(f.sources, f.objects, unused()).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}

	var publications, references int
	if err := f.db.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM source_publications WHERE tenant_id = $1),
		(SELECT count(*) FROM source_archives WHERE tenant_id = $1)`, f.tenant).Scan(&publications, &references); err != nil {
		t.Fatal(err)
	}
	if publications != 0 || references != 0 {
		t.Fatalf("after the reconciler: %d attempts and %d references left, want none", publications, references)
	}
	if left := f.tenantObjects(t); len(left) != 0 {
		t.Fatalf("objects stored by a publish that never wrote: %v", left)
	}
	if n := f.queuedRows(t); n != 0 {
		t.Fatalf("%d removals queued for a publish that never wrote", n)
	}
}

// The answer of a committed publish is lost and the client sends the same
// request again. The retry stores nothing, resolves to the same object and
// keeps one provenance row: the upload happened once.
func TestARetriedPublishAfterALostAnswerStoresNothingAndRecordsOneUpload(t *testing.T) {
	f := newConsistencyFixture(t, "src-retry-lost-answer")
	ctx := context.Background()
	digest := strings.Repeat("4", 63) + "2"
	ref := sourcearchive.UploadRef(digest)
	rec := f.record(digest)
	var puts atomic.Int32
	if err := f.sources.Publish(ctx, f.tenant, ref, rec, f.countingStore(&puts)); err != nil {
		t.Fatal(err)
	}
	first := f.resolvesIntact(t, ref)

	if err := f.sources.Publish(ctx, f.tenant, ref, rec, f.countingStore(&puts)); err != nil {
		t.Fatalf("the retried publish = %v", err)
	}

	if n := puts.Load(); n != 1 {
		t.Fatalf("%d PUTs for one upload sent twice, want 1", n)
	}
	if again := f.resolvesIntact(t, ref); again.ObjectID != first.ObjectID {
		t.Fatalf("the retry resolves to %s, want %s", again.ObjectID, first.ObjectID)
	}
	uploads, err := f.sources.Uploads(ctx, f.tenant, ref)
	if err != nil {
		t.Fatal(err)
	}
	if len(uploads) != 1 {
		t.Fatalf("uploads recorded = %+v, want the one upload once", uploads)
	}
}

// --- recovering unfinished publishes, with the reconciler's clock ---

// A write is storing its object when the reconciler, past the window, comes to
// drop the attempt: the drop waits for the write's lock, then finds the
// attempt finished, and the reference and its object stay.
func TestAReconcilerWaitsForAWriteInProgressAndKeepsWhatItStored(t *testing.T) {
	f := newConsistencyFixture(t, "src-recover-wait")
	ctx := context.Background()
	digest := strings.Repeat("ab", 32)
	ref := sourcearchive.UploadRef(digest)
	writer, reconciler := f.session(t), f.session(t)
	g := newGate(t)
	published := make(chan error, 1)
	go func() {
		published <- writer.sources.Publish(ctx, f.tenant, ref, f.record(digest), f.gatedStore(g))
	}()
	g.awaitReached(t)
	reconciled := make(chan error, 1)
	go func() {
		_, err := f.reconcilerAt(reconciler.sources, f.objects, time.Now().Add(3*time.Hour)).RunOnce(ctx)
		reconciled <- err
	}()
	f.awaitBlockedBy(t, reconciler, writer)
	g.open()
	if err := <-published; err != nil {
		t.Fatalf("the write = %v", err)
	}
	if err := <-reconciled; err != nil {
		t.Fatal(err)
	}
	f.resolvesIntact(t, ref)
}

// An attempt is reserved and never written; past the window the reconciler
// drops it and removes the object its key holds. The write, resumed after
// another publish recorded the reference again, stores nothing.
func TestAWriteResumedAfterTheReconcilerDroppedItStoresNothing(t *testing.T) {
	f := newConsistencyFixture(t, "src-recover-resume")
	ctx := context.Background()
	digest := strings.Repeat("cd", 32)
	ref := sourcearchive.UploadRef(digest)
	publication, err := f.sources.Reserve(ctx, f.tenant, ref, f.record(digest))
	if err != nil {
		t.Fatal(err)
	}
	landed := sourcearchive.ObjectKey(f.tenant, digest, publication)
	if err := f.storeObject()(ctx, landed); err != nil { // an earlier store of the attempt that landed
		t.Fatal(err)
	}
	if n, err := f.reconcilerAt(f.sources, f.objects, time.Now().Add(3*time.Hour)).RunOnce(ctx); err != nil || n != 1 {
		t.Fatalf("reconciler = %d, %v; want the attempt's object removed", n, err)
	}
	if f.objects.has(journeyBucket, landed) {
		t.Fatal("the object of a dropped attempt is still stored")
	}
	if _, err := f.sources.Lookup(ctx, f.tenant, ref); !errors.Is(err, sourcearchive.ErrNotRecorded) {
		t.Fatalf("the reference of a dropped attempt resolves: %v", err)
	}

	if err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), f.storeObject()); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	if err := f.sources.Write(ctx, f.tenant, ref, publication, f.record(digest), f.countingStore(&calls)); !errors.Is(err, store.ErrPublicationAbandoned) || calls.Load() != 0 {
		t.Fatalf("the resumed write = %v after %d stores, want ErrPublicationAbandoned and none", err, calls.Load())
	}
	if rec := f.resolvesIntact(t, ref); rec.ObjectID == publication {
		t.Fatal("the reference resolves to the dropped attempt's object")
	}
}

// The protocol never queues an object something names. A queue row that does,
// whatever wrote it, is refused: the object and the row stay, and the
// reference keeps resolving.
func TestARemovalOfAnObjectStillNamedIsRefused(t *testing.T) {
	f := newConsistencyFixture(t, "src-named")
	ctx := context.Background()
	digest := strings.Repeat("ef", 32)
	ref := sourcearchive.UploadRef(digest)
	if err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), f.storeObject()); err != nil {
		t.Fatal(err)
	}
	rec := f.resolvesIntact(t, ref)
	if _, err := f.db.Exec(ctx, `INSERT INTO source_archive_deletions (tenant_id, digest, object_id) VALUES ($1, $2, $3::uuid)`,
		f.tenant, digest, rec.ObjectID); err != nil {
		t.Fatal(err)
	}
	st := sourcearchive.Stored{TenantID: f.tenant, Digest: digest, ObjectID: rec.ObjectID}
	removed := false
	gone, err := f.sources.FinishRemoval(ctx, st, func(context.Context) error { removed = true; return nil })
	if !errors.Is(err, store.ErrQueuedObjectNamed) || gone || removed {
		t.Fatalf("FinishRemoval of a named object = %v, %v, removal ran: %v; want ErrQueuedObjectNamed and nothing removed", gone, err, removed)
	}
	if !f.queuedObject(t, rec.ObjectID) {
		t.Fatal("the refused removal dropped its queue row")
	}
	f.resolvesIntact(t, ref)
}

// A write whose connection was lost leaves its attempt and, once its PUT
// lands, an object under the attempt's id. Collecting the reference queues
// that object with it, so the collector removes it without the reconciler.
func TestCollectingAReferenceQueuesTheObjectOfItsLostWrite(t *testing.T) {
	f := newConsistencyFixture(t, "src-lost-collect")
	ctx := context.Background()
	digest := strings.Repeat("fe", 32)
	writer := f.session(t)
	g := newGate(t)
	published := make(chan error, 1)
	go func() {
		published <- writer.sources.Publish(ctx, f.tenant, sourcearchive.UploadRef(digest), f.record(digest), f.gatedStore(g))
	}()
	g.awaitReached(t)
	f.terminate(t, writer)
	g.open()
	if err := <-published; err == nil {
		t.Fatal("a publish that lost its connection reported success")
	}
	if len(f.tenantObjects(t)) != 1 {
		t.Fatal("the lost write's object did not land")
	}
	f.accountedFor(t)
	if _, err := f.collectorAt(f.sources, f.objects, unused()).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if left := f.tenantObjects(t); len(left) > 0 || f.queuedRows(t) > 0 {
		t.Fatalf("the collector left the lost write's object (%v) or its queue row", left)
	}
}

// A reservation that starts while a team deletion holds the tenant waits for
// it and is then refused as abandoned, with nothing recorded.
func TestAReserveBehindATeamDeletionIsAbandoned(t *testing.T) {
	f := newConsistencyFixture(t, "src-reserve-parked")
	ctx := context.Background()
	digest := strings.Repeat("ba", 32)
	deletion, _, commitBlocker, deleted := f.parkTeamDeletion(t)
	reserver := f.session(t)
	reserved := make(chan error, 1)
	go func() {
		_, err := reserver.sources.Reserve(ctx, f.tenant, sourcearchive.UploadRef(digest), f.record(digest))
		reserved <- err
	}()
	f.awaitBlockedBy(t, reserver, deletion)
	commitBlocker()
	if err := <-deleted; err != nil {
		t.Fatalf("delete the team: %v", err)
	}
	if err := <-reserved; !errors.Is(err, store.ErrPublicationAbandoned) {
		t.Fatalf("the reservation behind the team deletion = %v, want ErrPublicationAbandoned", err)
	}
	var rows int
	if err := f.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM source_archives WHERE tenant_id = $1) + (SELECT count(*) FROM source_publications WHERE tenant_id = $1)`, f.tenant).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("the refused reservation left %d rows (%v)", rows, err)
	}
}

// noDeadlock fails on SQLSTATE 40P01: two transactions that waited for each
// other, one of which PostgreSQL aborted.
func noDeadlock(t *testing.T, step string, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
		t.Fatalf("%s was aborted as a deadlock: %v", step, err)
	}
	if err != nil {
		t.Fatalf("%s: %v", step, err)
	}
}

// queueRows counts the queued removals of one object of the tenant.
func (f consistencyFixture) queueRows(t *testing.T, objectID string) int {
	t.Helper()
	var n int
	if err := f.db.QueryRow(context.Background(),
		`SELECT count(*) FROM source_archive_deletions WHERE tenant_id = $1 AND object_id = $2::uuid`, f.tenant, objectID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The team deletion holds the tenant and has queued the object; a collection
// of the same archive waits for the tenant, then finds it gone. Neither is
// aborted, and the object is queued once.
func TestACollectionBehindATeamDeletionWaitsForItWithoutADeadlock(t *testing.T) {
	f := newConsistencyFixture(t, "src-collect-behind-delete")
	ctx := context.Background()
	digest := strings.Repeat("3", 64)
	ref := sourcearchive.UploadRef(digest)
	if err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), f.storeObject()); err != nil {
		t.Fatal(err)
	}
	rec := f.resolvesIntact(t, ref)
	deletion, _, commitBlocker, deleted := f.parkTeamDeletion(t)

	collector := f.session(t)
	collected := make(chan error, 1)
	go func() {
		_, err := collector.sources.QueueRemoval(ctx, sourcearchive.Stored{TenantID: f.tenant, Digest: digest}, unused())
		collected <- err
	}()
	f.awaitBlockedBy(t, collector, deletion)
	commitBlocker()
	noDeadlock(t, "the team deletion", <-deleted)
	noDeadlock(t, "the collection behind it", <-collected)
	if n := f.queueRows(t, rec.ObjectID); n != 1 {
		t.Fatalf("the object is queued %d times, want once", n)
	}
}

// The collection holds the tenant first, waiting for the archive's lock; the
// team deletion waits for the collection, then queues what is left. Neither
// is aborted, and the object is queued once.
func TestATeamDeletionBehindACollectionWaitsForItWithoutADeadlock(t *testing.T) {
	f := newConsistencyFixture(t, "src-delete-behind-collect")
	ctx := context.Background()
	digest := strings.Repeat("2", 64)
	ref := sourcearchive.UploadRef(digest)
	if err := f.sources.Publish(ctx, f.tenant, ref, f.record(digest), f.storeObject()); err != nil {
		t.Fatal(err)
	}
	rec := f.resolvesIntact(t, ref)

	holder := f.session(t)
	tx, err := holder.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1 || '/' || $2, 0))`, f.tenant, digest); err != nil {
		t.Fatal(err)
	}
	collector := f.session(t)
	collected := make(chan error, 1)
	go func() {
		_, err := collector.sources.QueueRemoval(ctx, sourcearchive.Stored{TenantID: f.tenant, Digest: digest}, unused())
		collected <- err
	}()
	f.awaitBlockedBy(t, collector, holder)

	deletion := f.session(t)
	// Clean-ups run last first: the holder's lock goes before the pools of the
	// sessions waiting on it close.
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	deleted := make(chan error, 1)
	go func() { deleted <- f.deleteTenantOn(ctx, deletion.pool) }()
	f.awaitBlockedBy(t, deletion, collector)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	noDeadlock(t, "the collection", <-collected)
	noDeadlock(t, "the team deletion behind it", <-deleted)
	if n := f.queueRows(t, rec.ObjectID); n != 1 {
		t.Fatalf("the object is queued %d times, want once", n)
	}
}

// A write stored its object and failed to confirm it, so only its attempt
// accounts for the object. A team deletion queues the attempt's object and
// waits; the reconciler drops the attempt and reads a page in which the
// object looks unaccounted, because the queue row is not committed yet. Once
// the deletion commits, the reconciler's check under the archive's lock finds
// the queued removal and deletes nothing: the queue owns the object.
func TestAnOrphanQueuedAfterThePageWasReadIsLeftToItsQueue(t *testing.T) {
	f := newConsistencyFixture(t, "src-orphan-late-queue")
	ctx := context.Background()
	digest := strings.Repeat("1", 64)
	ref := sourcearchive.UploadRef(digest)
	publication, err := f.sources.Reserve(ctx, f.tenant, ref, f.record(digest))
	if err != nil {
		t.Fatal(err)
	}
	storeThenFail := func(ctx context.Context, key string) error {
		if err := f.storeObject()(ctx, key); err != nil {
			return err
		}
		return errors.New("the confirmation never ran")
	}
	if err := f.sources.Write(ctx, f.tenant, ref, publication, f.record(digest), storeThenFail); err == nil {
		t.Fatal("the write whose confirmation failed reported success")
	}
	object := sourcearchive.Stored{TenantID: f.tenant, Digest: digest, ObjectID: publication}

	_, _, commitBlocker, deleted := f.parkTeamDeletion(t)
	if err := f.sources.AbandonPublication(ctx, sourcearchive.Publication{ID: publication, TenantID: f.tenant, Ref: ref, Digest: digest}); err != nil {
		t.Fatalf("drop the attempt: %v", err)
	}
	candidates, err := f.sources.UnaccountedObjects(ctx, []sourcearchive.Stored{object})
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 {
		t.Fatalf("the page before the deletion commits = %v, want the object as a candidate", candidates)
	}
	commitBlocker()
	if err := <-deleted; err != nil {
		t.Fatalf("delete the team: %v", err)
	}

	var deletes atomic.Int32
	gone, err := f.sources.RemoveOrphan(ctx, object, func(context.Context) error {
		deletes.Add(1)
		return f.objects.Remove(ctx, journeyBucket, object.Key())
	})
	if err != nil || gone || deletes.Load() != 0 {
		t.Fatalf("RemoveOrphan of a queued object = %v, %v with %d deletes, want false, nil and none", gone, err, deletes.Load())
	}
	if !f.queuedObject(t, publication) {
		t.Fatal("the queued removal of the object is gone")
	}
	if !slices.ContainsFunc(f.tenantObjects(t), func(st sourcearchive.Stored) bool { return st.ObjectID == publication }) {
		t.Fatal("the object its queue owns was removed")
	}

	// The other order: the page read after the deletion committed already
	// leaves the object out.
	candidates, err = f.sources.UnaccountedObjects(ctx, []sourcearchive.Stored{object})
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 0 {
		t.Fatalf("the page after the deletion committed = %v, want no candidate", candidates)
	}
}

// The other order of the race above: the reconciler's check under the
// archive's lock found the object unaccounted and its DELETE is in flight when
// a team deletion starts. The deletion queues the tenant's objects; it must
// wait for the removal to end, or the queue would own an object another actor
// is removing. The removal holds the tenant's key share lock, which the
// deletion's lock on the tenant waits for.
func TestATeamDeletionWaitsForAnOrphanRemovalInFlight(t *testing.T) {
	f := newConsistencyFixture(t, "src-orphan-vs-deletion")
	ctx := context.Background()
	digest := strings.Repeat("2", 64)
	ref := sourcearchive.UploadRef(digest)
	publication, err := f.sources.Reserve(ctx, f.tenant, ref, f.record(digest))
	if err != nil {
		t.Fatal(err)
	}
	storeThenFail := func(ctx context.Context, key string) error {
		if err := f.storeObject()(ctx, key); err != nil {
			return err
		}
		return errors.New("the confirmation never ran")
	}
	if err := f.sources.Write(ctx, f.tenant, ref, publication, f.record(digest), storeThenFail); err == nil {
		t.Fatal("the write whose confirmation failed reported success")
	}
	if err := f.sources.AbandonPublication(ctx, sourcearchive.Publication{ID: publication, TenantID: f.tenant, Ref: ref, Digest: digest}); err != nil {
		t.Fatalf("drop the attempt: %v", err)
	}
	object := sourcearchive.Stored{TenantID: f.tenant, Digest: digest, ObjectID: publication}

	reconciler, deletion := f.session(t), f.session(t)
	inFlight := newGate(t)
	removed := make(chan error, 1)
	go func() {
		_, err := reconciler.sources.RemoveOrphan(ctx, object, func(ctx context.Context) error {
			inFlight.pass()
			return f.objects.Remove(ctx, journeyBucket, object.Key())
		})
		removed <- err
	}()
	inFlight.awaitReached(t)

	deleted := make(chan error, 1)
	go func() { deleted <- f.deleteTenantOn(ctx, deletion.pool) }()
	deadline := time.Now().Add(barrierDeadline)
	for waiting := false; !waiting; {
		select {
		case err := <-deleted:
			t.Fatalf("the team deletion committed (%v) while the orphan's removal was in flight", err)
		default:
		}
		if err := f.db.QueryRow(ctx, `SELECT $2::int = ANY(pg_blocking_pids($1::int))`, deletion.pid, reconciler.pid).Scan(&waiting); err != nil {
			t.Fatalf("read pg_blocking_pids: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("the team deletion neither waited for the removal nor committed")
		}
	}

	inFlight.open()
	if err := <-removed; err != nil {
		t.Fatalf("RemoveOrphan: %v", err)
	}
	if err := <-deleted; err != nil {
		t.Fatalf("delete the team: %v", err)
	}
}

// A later upload of the reference from another commit, and then from the
// first one again, are uploads of their own: only a repeat of the latest
// provenance is taken for a retry.
func TestUploadsFromAnotherCommitAreEachRecorded(t *testing.T) {
	f := newConsistencyFixture(t, "src-uploads-history")
	ctx := context.Background()
	digest := strings.Repeat("5", 63) + "3"
	ref := sourcearchive.UploadRef(digest)
	first, second := f.record(digest), f.record(digest)
	second.CommitSHA = strings.Repeat("d", 40)
	for _, rec := range []sourcearchive.Record{first, second, first} {
		if err := f.sources.Publish(ctx, f.tenant, ref, rec, f.storeObject()); err != nil {
			t.Fatal(err)
		}
	}
	uploads, err := f.sources.Uploads(ctx, f.tenant, ref)
	if err != nil {
		t.Fatal(err)
	}
	var commits []string
	for _, u := range uploads {
		commits = append(commits, u.CommitSHA[:1])
	}
	if strings.Join(commits, "") != "cdc" {
		t.Fatalf("uploads, latest first, are from commits %v, want c, d, c", commits)
	}
}
