// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The durable inbox of GitHub webhook deliveries (migration 000103, #879) against a real
// PostgreSQL, on the cross-tenant pool the API runs it on (loop_runtime_worker). These are
// the rules the workers in internal/github/webhook rely on, and that their in-memory double
// (memory_inbox_test.go) imitates: a delivery id is recorded once; a claim takes a due
// delivery no live lease holds; a claim whose lease ran out and was taken over changes
// nothing; only the latest delivery of a subject is claimed, never while another of the
// subject is held, and older ones are superseded; only completed and superseded
// deliveries age out; any error text can be recorded.
//
//	DATABASE_URL=<owner> LOOP_RUNTIME_WORKER_DATABASE_URL=<loop_runtime_worker> \
//	  go test ./tests/integration/ -run WebhookInbox -v

type webhookInboxFixture struct {
	inbox *store.PostgresWebhookInbox
	gc    *store.PostgresBuildGCStore
	seed  *sql.DB
	ids   []string
}

func newWebhookInboxFixture(t *testing.T) *webhookInboxFixture {
	t.Helper()
	pool := seedPool(t)
	seed, err := sql.Open("pgx", seedDBURL())
	if err != nil {
		t.Fatalf("open seed DB: %v", err)
	}
	t.Cleanup(func() { _ = seed.Close() })
	adapter := &db.PgxAdapter{Pool: pool}
	f := &webhookInboxFixture{inbox: &store.PostgresWebhookInbox{DB: adapter}, gc: &store.PostgresBuildGCStore{DB: adapter}, seed: seed}
	// Deliveries other tests left due would be claimed here: hold them off for the test.
	if _, err := seed.Exec(`UPDATE github_webhook_deliveries SET next_attempt_at = now() + interval '1 hour' WHERE state = 'pending'`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, id := range f.ids {
			if _, err := seed.Exec(`DELETE FROM github_webhook_deliveries WHERE delivery_id = $1`, id); err != nil {
				t.Errorf("cleanup %s: %v", id, err)
			}
		}
	})
	return f
}

func (f *webhookInboxFixture) id(t *testing.T) string {
	t.Helper()
	id := "it-" + uuid.NewString()
	f.ids = append(f.ids, id)
	return id
}

func (f *webhookInboxFixture) accept(t *testing.T, id string) {
	t.Helper()
	f.acceptAbout(t, id, "")
}

func (f *webhookInboxFixture) acceptAbout(t *testing.T, id, subject string) {
	t.Helper()
	ok, err := f.inbox.Accept(context.Background(), id, "push", subject, []byte(`{"ref":"refs/heads/main"}`))
	if err != nil || !ok {
		t.Fatalf("accept %s = %v, %v; want recorded", id, ok, err)
	}
}

// claimOne claims until it gets the delivery named id, failing on any other.
func (f *webhookInboxFixture) claim(t *testing.T, lease time.Duration) *ports.WebhookDelivery {
	t.Helper()
	d, err := f.inbox.Claim(context.Background(), lease)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestWebhookInboxRecordsADeliveryIDOnce(t *testing.T) {
	f := newWebhookInboxFixture(t)
	id := f.id(t)
	f.accept(t, id)

	again, err := f.inbox.Accept(context.Background(), id, "push", "", []byte(`{"ref":"other"}`))

	if err != nil || again {
		t.Fatalf("second accept = %v, %v; want not recorded", again, err)
	}
	d := f.claim(t, time.Minute)
	if d == nil || d.ID != id || string(d.Payload) != `{"ref":"refs/heads/main"}` || d.Attempts != 1 {
		t.Fatalf("claim = %+v; want the first payload, attempt 1", d)
	}
	if next := f.claim(t, time.Minute); next != nil {
		t.Fatalf("a held delivery was claimed again: %+v", next)
	}
}

// Concurrent claims never hand the same delivery to two workers.
func TestWebhookInboxConcurrentClaimsTakeDifferentDeliveries(t *testing.T) {
	f := newWebhookInboxFixture(t)
	want := map[string]bool{}
	for range 8 {
		id := f.id(t)
		f.accept(t, id)
		want[id] = true
	}

	var mu sync.Mutex
	got := map[string]int{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d, err := f.inbox.Claim(context.Background(), time.Minute)
			if err != nil {
				t.Error(err)
				return
			}
			if d != nil {
				mu.Lock()
				got[d.ID]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if len(got) != len(want) {
		t.Errorf("claimed %d deliveries, want %d: %v", len(got), len(want), got)
	}
	for id, n := range got {
		if n != 1 || !want[id] {
			t.Errorf("delivery %s claimed %d times", id, n)
		}
	}
}

// A lease that ran out lets another worker take the delivery, and the first claim
// can no longer complete, retry or bury it.
func TestWebhookInboxAnExpiredLeaseIsTakenOverAndFencesTheOldClaim(t *testing.T) {
	f := newWebhookInboxFixture(t)
	id := f.id(t)
	f.accept(t, id)
	ctx := context.Background()
	first := f.claim(t, time.Minute)

	if _, err := f.seed.Exec(`UPDATE github_webhook_deliveries SET lease_until = now() - interval '1 second' WHERE delivery_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	second := f.claim(t, time.Minute)

	if second == nil || second.ID != id || second.Attempts != 2 || second.LeaseToken == first.LeaseToken {
		t.Fatalf("claim after expiry = %+v; want the delivery again, attempt 2, a new token", second)
	}
	for name, write := range map[string]func() (bool, error){
		"complete": func() (bool, error) { return f.inbox.Complete(ctx, *first) },
		"retry":    func() (bool, error) { return f.inbox.Retry(ctx, *first, time.Now(), "late") },
		"bury":     func() (bool, error) { return f.inbox.Bury(ctx, *first, "late") },
		"extend":   func() (bool, error) { return f.inbox.Extend(ctx, *first, time.Minute) },
		"release":  func() (bool, error) { return f.inbox.Release(ctx, *first) },
	} {
		if held, err := write(); err != nil || held {
			t.Errorf("%s by the expired claim = %v, %v; want refused", name, held, err)
		}
	}
	if held, err := f.inbox.Complete(ctx, *second); err != nil || !held {
		t.Fatalf("complete by the current claim = %v, %v; want done", held, err)
	}
}

// A retried delivery waits for its time; a released one is due at once, its attempt not counted.
func TestWebhookInboxRetryWaitsAndReleaseDoesNotCount(t *testing.T) {
	f := newWebhookInboxFixture(t)
	id := f.id(t)
	f.accept(t, id)
	ctx := context.Background()

	d := f.claim(t, time.Minute)
	if held, err := f.inbox.Retry(ctx, *d, time.Now().Add(time.Hour), "GitHub answered 502"); err != nil || !held {
		t.Fatalf("retry = %v, %v", held, err)
	}
	if early := f.claim(t, time.Minute); early != nil {
		t.Fatalf("a delivery was claimed before its retry was due: %+v", early)
	}
	if _, err := f.seed.Exec(`UPDATE github_webhook_deliveries SET next_attempt_at = now() WHERE delivery_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	d = f.claim(t, time.Minute)
	if d == nil || d.Attempts != 2 {
		t.Fatalf("claim when due = %+v; want attempt 2", d)
	}
	if held, err := f.inbox.Release(ctx, *d); err != nil || !held {
		t.Fatalf("release = %v, %v", held, err)
	}
	if d = f.claim(t, time.Minute); d == nil || d.Attempts != 2 {
		t.Fatalf("claim after release = %+v; want attempt 2 again", d)
	}
}

// Completed deliveries age out with the GC; pending and dead ones stay, a dead one with
// its payload and error.
func TestWebhookInboxOnlyCompletedDeliveriesAgeOut(t *testing.T) {
	f := newWebhookInboxFixture(t)
	ctx := context.Background()
	done, dead, pending := f.id(t), f.id(t), f.id(t)
	f.accept(t, done)
	f.accept(t, dead)
	d := f.claim(t, time.Minute)
	if held, err := f.inbox.Complete(ctx, *d); err != nil || !held {
		t.Fatal(err)
	}
	d = f.claim(t, time.Minute)
	if held, err := f.inbox.Bury(ctx, *d, "the build plane refused the build"); err != nil || !held {
		t.Fatal(err)
	}
	f.accept(t, pending)
	if _, err := f.seed.Exec(`UPDATE github_webhook_deliveries SET received_at = now() - interval '30 days', completed_at = CASE WHEN state = 'completed' THEN now() - interval '30 days' END WHERE delivery_id = ANY($1)`, []string{done, dead, pending}); err != nil {
		t.Fatal(err)
	}
	counts, err := f.inbox.Counts(ctx)
	if err != nil || counts.Pending < 1 || counts.Dead < 1 || counts.OldestPending < 29*24*time.Hour {
		t.Fatalf("counts = %+v, %v; want our pending and dead one, the oldest 30 days old", counts, err)
	}

	if _, err := f.gc.DeleteOldWebhookDeliveries(ctx, 7*24*time.Hour); err != nil {
		t.Fatal(err)
	}

	left := map[string]string{}
	rows, err := f.seed.Query(`SELECT delivery_id, state || ':' || last_error || ':' || (payload IS NOT NULL)::text FROM github_webhook_deliveries WHERE delivery_id = ANY($1)`, []string{done, dead, pending})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, v string
		if err := rows.Scan(&id, &v); err != nil {
			t.Fatal(err)
		}
		left[id] = v
	}
	if _, ok := left[done]; ok {
		t.Errorf("a completed delivery past the window was kept")
	}
	if !strings.HasPrefix(left[dead], "dead:the build plane refused the build:true") {
		t.Errorf("dead delivery = %q; want kept with its error and payload", left[dead])
	}
	if !strings.HasPrefix(left[pending], "pending:") {
		t.Errorf("pending delivery = %q; want kept", left[pending])
	}
}

// Only the latest delivery of a subject is claimed, and the older one is superseded.
// While a delivery of the subject is held, a later one waits, and the held one is not
// superseded under its worker.
func TestWebhookInboxOnlyTheLatestDeliveryOfASubjectIsClaimed(t *testing.T) {
	f := newWebhookInboxFixture(t)
	ctx := context.Background()
	subject := "push:it-" + uuid.NewString() + ":refs/heads/main"
	older, newer := f.id(t), f.id(t)
	f.acceptAbout(t, older, subject)
	f.acceptAbout(t, newer, subject)

	d := f.claim(t, time.Minute)
	if d == nil || d.ID != newer {
		t.Fatalf("claim = %+v; want the later delivery %s", d, newer)
	}
	if n, err := f.inbox.Supersede(ctx); err != nil || n < 1 {
		t.Fatalf("supersede = %d, %v; want the older delivery superseded", n, err)
	}
	var state string
	if err := f.seed.QueryRow(`SELECT state || ':' || (payload IS NULL)::text FROM github_webhook_deliveries WHERE delivery_id = $1`, older).Scan(&state); err != nil || state != "superseded:true" {
		t.Fatalf("older delivery = %q, %v; want superseded with its payload dropped", state, err)
	}

	later := f.id(t)
	f.acceptAbout(t, later, subject)
	if early := f.claim(t, time.Minute); early != nil {
		t.Fatalf("a delivery was claimed while another of its subject was held: %+v", early)
	}
	if _, err := f.inbox.Supersede(ctx); err != nil {
		t.Fatal(err)
	}
	if held, err := f.inbox.Complete(ctx, *d); err != nil || !held {
		t.Fatalf("complete of the held delivery = %v, %v; want it still held, not superseded", held, err)
	}
	if d = f.claim(t, time.Minute); d == nil || d.ID != later {
		t.Fatalf("claim once the subject is free = %+v; want %s", d, later)
	}

	if _, err := f.seed.Exec(`UPDATE github_webhook_deliveries SET completed_at = now() - interval '30 days' WHERE delivery_id = $1`, older); err != nil {
		t.Fatal(err)
	}
	if _, err := f.gc.DeleteOldWebhookDeliveries(ctx, 7*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := f.seed.QueryRow(`SELECT count(*) FROM github_webhook_deliveries WHERE delivery_id = $1`, older).Scan(&left); err != nil || left != 0 {
		t.Fatalf("superseded delivery past the window: %d rows, %v; want aged out", left, err)
	}
}

// An error that quotes a response body can hold a zero byte, invalid UTF-8 or a page of
// HTML; PostgreSQL refused such a text, and the delivery could be neither retried nor
// buried.
func TestWebhookInboxAnyErrorTextIsRecorded(t *testing.T) {
	f := newWebhookInboxFixture(t)
	ctx := context.Background()
	id := f.id(t)
	f.accept(t, id)
	text := "GitHub answered 502: \x00\xff\xfe " + strings.Repeat("<html>", 2000)

	d := f.claim(t, time.Minute)
	if held, err := f.inbox.Retry(ctx, *d, time.Now(), text); err != nil || !held {
		t.Fatalf("retry with a raw error text = %v, %v", held, err)
	}
	d = f.claim(t, time.Minute)
	if held, err := f.inbox.Bury(ctx, *d, text); err != nil || !held {
		t.Fatalf("bury with a raw error text = %v, %v", held, err)
	}
}

// Before a claimed delivery runs, the worker confirms its claim: it fails when another
// claim of the subject crossed it, when a later delivery of the subject was recorded
// (whatever became of it), and when the token no longer names the claim.
func TestWebhookInboxAClaimIsConfirmedOnlyWhileItStands(t *testing.T) {
	f := newWebhookInboxFixture(t)
	ctx := context.Background()
	subject := "installation:it-" + uuid.NewString()
	first, second := f.id(t), f.id(t)
	f.acceptAbout(t, first, subject)
	d := f.claim(t, time.Minute)
	if d == nil || d.ID != first {
		t.Fatalf("claim = %+v; want %s", d, first)
	}
	if ok, err := f.inbox.Confirm(ctx, *d); err != nil || !ok {
		t.Fatalf("confirm with no other delivery = %v, %v; want true", ok, err)
	}

	// A token the delivery no longer carries confirms nothing, though nothing else of the subject stands in the way.
	lost := *d
	lost.LeaseToken = uuid.NewString()
	if ok, err := f.inbox.Confirm(ctx, lost); err != nil || ok {
		t.Fatalf("confirm with a lost token = %v, %v; want false", ok, err)
	}

	// A later delivery of the subject, recorded while the claim's statement ran and
	// already done by the time the worker asks: "deleted" ran, "created" must not.
	f.acceptAbout(t, second, subject)
	if _, err := f.seed.Exec(`UPDATE github_webhook_deliveries SET state = 'completed', completed_at = now(), payload = NULL WHERE delivery_id = $1`, second); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.inbox.Confirm(ctx, *d); err != nil || ok {
		t.Fatalf("confirm with a later delivery done = %v, %v; want false", ok, err)
	}

	// A crossed claim: another worker holds a later delivery of the subject.
	third, fourth := f.id(t), f.id(t)
	other := "installation:it-" + uuid.NewString()
	f.acceptAbout(t, third, other)
	held := f.claim(t, time.Minute)
	f.acceptAbout(t, fourth, other)
	if _, err := f.seed.Exec(`UPDATE github_webhook_deliveries SET lease_until = now() + interval '1 minute', lease_token = $2, attempts = 1 WHERE delivery_id = $1`, fourth, uuid.New()); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.inbox.Confirm(ctx, *held); err != nil || ok {
		t.Fatalf("confirm with a crossed claim = %v, %v; want false", ok, err)
	}
}

// Two deliveries of a subject recorded at the same timestamp keep the order they were
// recorded in, whatever their ids: ordering by (received_at, delivery_id) dropped the
// later one when its GUID sorted first (#879).
func TestWebhookInboxDeliveriesOfOneTimestampKeepTheirOrder(t *testing.T) {
	f := newWebhookInboxFixture(t)
	ctx := context.Background()
	subject := "installation:it-" + uuid.NewString()
	earlier, later := "it-f"+uuid.NewString(), "it-a"+uuid.NewString()
	f.ids = append(f.ids, earlier, later)
	f.acceptAbout(t, earlier, subject)
	f.acceptAbout(t, later, subject)
	if _, err := f.seed.Exec(`UPDATE github_webhook_deliveries SET received_at = '2026-12-24T00:00:00Z' WHERE delivery_id = ANY($1)`, []string{earlier, later}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.inbox.Supersede(ctx); err != nil {
		t.Fatal(err)
	}
	d := f.claim(t, time.Minute)
	if d == nil || d.ID != later {
		t.Fatalf("claim = %+v; want the later delivery %s", d, later)
	}
}
