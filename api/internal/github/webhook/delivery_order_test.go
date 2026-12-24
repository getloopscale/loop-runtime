// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package webhook

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func deliverInstallation(t *testing.T, h *Handler, deliveryID, action string) int {
	t.Helper()
	return deliver(t, h, deliveryID, "installation", `{"action":"`+action+`","installation":{"id":42,"account":{"login":"acme"}}}`)
}

// An installation "created" that failed and was retried after the "deleted" that
// followed it recorded the installation again (#879): only the latest delivery of
// a subject is processed.
func TestWebhook_AnOlderDeliveryIsSupersededByALaterOneOfItsSubject(t *testing.T) {
	inbox := newMemoryInbox()
	var created, deleted atomic.Int32
	h := newInboxHandler(t.Context(), slog.Default(), inbox, Config{RetryBase: 150 * time.Millisecond, RetryMax: 150 * time.Millisecond}).
		OnInstallation(func(_ context.Context, e InstallationEvent) error {
			if e.Action == "created" {
				created.Add(1)
				return errors.New("database unavailable")
			}
			deleted.Add(1)
			return nil
		})
	h.Start()

	deliverInstallation(t, h, "created-1", "created")
	waitFor(t, func() bool { return inbox.row("created-1").lastError != "" })
	deliverInstallation(t, h, "deleted-1", "deleted")
	waitFor(t, func() bool { return inbox.row("deleted-1").state == "completed" })
	time.Sleep(400 * time.Millisecond) // the retry of "created" was due by now

	if got := created.Load(); got != 1 {
		t.Errorf(`"created" ran %d times, want 1: the later "deleted" replaces it`, got)
	}
	if r := inbox.row("created-1"); r.state != "superseded" {
		t.Errorf(`"created" row state = %q, want superseded`, r.state)
	}
}

// Two deliveries of one subject never run at once: the later waits for the
// earlier, whose lease it would otherwise race.
func TestWebhook_DeliveriesOfOneSubjectNeverRunAtOnce(t *testing.T) {
	inbox := newMemoryInbox()
	release := make(chan struct{})
	var running, peak, runs atomic.Int32
	h := newInboxHandler(t.Context(), slog.Default(), inbox, Config{}).OnPush(func(context.Context, PushEvent) error {
		n := running.Add(1)
		defer running.Add(-1)
		if n > peak.Load() {
			peak.Store(n)
		}
		if runs.Add(1) == 1 {
			<-release
		}
		return nil
	})
	h.Start()

	deliverPush(t, h, "first")
	waitFor(t, func() bool { return running.Load() == 1 })
	deliverPush(t, h, "second")
	time.Sleep(200 * time.Millisecond) // the second would have started by now
	if got := peak.Load(); got != 1 {
		t.Errorf("%d deliveries of one subject ran at once, want 1", got)
	}
	close(release)
	waitFor(t, func() bool { return inbox.row("second").state == "completed" })
}

// A handler that panicked killed the pod, and the next pod to claim the delivery
// panicked the same way, with no attempt limit to stop it (#879).
func TestWebhook_AHandlerThatPanicsBuriesTheDelivery(t *testing.T) {
	inbox := newMemoryInbox()
	var runs atomic.Int32
	h := newInboxHandler(t.Context(), slog.Default(), inbox, Config{}).OnPush(func(context.Context, PushEvent) error {
		runs.Add(1)
		panic("nil map")
	})
	h.Start()

	deliverPush(t, h, "panics-1")
	waitFor(t, func() bool { return inbox.row("panics-1").state == "dead" })
	if got := runs.Load(); got != 1 {
		t.Errorf("the handler ran %d times, want 1", got)
	}
	if r := inbox.row("panics-1"); !strings.Contains(r.lastError, "panicked") {
		t.Errorf("last error = %q, want it to say the handler panicked", r.lastError)
	}
}

// Attempts whose outcome was never recorded (the pod died in them, or the inbox
// refused the outcome) count against the limit all the same.
func TestWebhook_ADeliveryPastItsAttemptsIsBuriedWithoutRunning(t *testing.T) {
	inbox := newMemoryInbox()
	cfg := Config{MaxAttempts: 3}
	inbox.seed("crashed-1", "push", "push:7:refs/heads/main", []byte(`{"ref":"refs/heads/main","repository":{"id":7}}`), cfg.MaxAttempts)
	var runs atomic.Int32
	h := newInboxHandler(t.Context(), slog.Default(), inbox, cfg).OnPush(func(context.Context, PushEvent) error {
		runs.Add(1)
		return nil
	})
	h.Start()

	waitFor(t, func() bool { return inbox.row("crashed-1").state == "dead" })
	if got := runs.Load(); got != 0 {
		t.Errorf("the handler ran %d times for a delivery past its attempts, want 0", got)
	}
}

// A worker that could not renew its lease went on with the delivery after the
// lease ended, while another worker could claim it (#879).
func TestWebhook_ALeaseThatCannotBeRenewedStopsTheAttemptBeforeItEnds(t *testing.T) {
	inbox := newMemoryInbox()
	inbox.setExtendErr(errors.New("connection refused"))
	const lease = 300 * time.Millisecond
	stopped := make(chan time.Duration, 1)
	h := newInboxHandler(t.Context(), slog.Default(), inbox, Config{Lease: lease, PollEvery: time.Hour}).OnPush(func(ctx context.Context, _ PushEvent) error {
		start := time.Now()
		select {
		case <-ctx.Done():
		case <-time.After(3 * lease):
		}
		stopped <- time.Since(start)
		return ctx.Err()
	})
	h.Start()

	deliverPush(t, h, "unrenewable-1")
	if ran := <-stopped; ran >= lease {
		t.Errorf("the attempt ran %v with its lease unrenewed, want it stopped within the lease of %v", ran, lease)
	}
	if r := inbox.row("unrenewable-1"); r.state != "pending" || r.lastError != "" {
		t.Errorf("row = %+v, want it pending and untouched: the claim is no longer this worker's to record", r)
	}
}

// A renewal stuck on the database outlived the lease: the check came only when
// it returned (#879).
func TestWebhook_ALeaseRenewalStuckOnTheDatabaseStopsTheAttemptBeforeTheLeaseEnds(t *testing.T) {
	for _, ignoresContext := range []bool{false, true} {
		t.Run(fmt.Sprintf("store ignores its context: %v", ignoresContext), func(t *testing.T) {
			testStuckRenewal(t, ignoresContext)
		})
	}
}

func testStuckRenewal(t *testing.T, ignoresContext bool) {
	inbox := newMemoryInbox()
	inbox.extendHangs, inbox.extendIgnoresContext, inbox.unhang = true, ignoresContext, make(chan struct{})
	t.Cleanup(func() { close(inbox.unhang) })
	const lease = 300 * time.Millisecond
	stopped := make(chan time.Duration, 1)
	h := newInboxHandler(t.Context(), slog.Default(), inbox, Config{Lease: lease, PollEvery: time.Hour}).OnPush(func(ctx context.Context, _ PushEvent) error {
		start := time.Now()
		select {
		case <-ctx.Done():
		case <-time.After(3 * lease):
		}
		stopped <- time.Since(start)
		return ctx.Err()
	})
	h.Start()

	deliverPush(t, h, "stuck-renewal-1")
	if ran := <-stopped; ran >= lease {
		t.Errorf("the attempt ran %v while its renewal hung, want it stopped within the lease of %v", ran, lease)
	}
}

// Wait returns only once the delivery the worker was running is given back, so
// the server does not close the database under it.
func TestWebhook_WaitReturnsOnceTheRunningDeliveryIsGivenBack(t *testing.T) {
	lifetime, stop := context.WithCancel(context.Background())
	inbox := newMemoryInbox()
	started := make(chan struct{})
	h := newInboxHandler(lifetime, slog.Default(), inbox, Config{}).OnPush(func(ctx context.Context, _ PushEvent) error {
		close(started)
		<-ctx.Done()
		time.Sleep(100 * time.Millisecond) // the deploy winds down
		return ctx.Err()
	})
	h.Start()
	deliverPush(t, h, "draining-1")
	<-started

	stop()
	h.Wait()
	if r := inbox.row("draining-1"); r.token != "" || r.attempts != 0 {
		t.Errorf("row when Wait returned = %+v, want it given back with 0 attempts", r)
	}
}

// The handler can tell a retry from a first attempt.
func TestWebhook_TheHandlerKnowsWhichAttemptItRuns(t *testing.T) {
	inbox := newMemoryInbox()
	attempts := make(chan int, 2)
	var runs atomic.Int32
	h := newInboxHandler(t.Context(), slog.Default(), inbox, fastRetries()).OnPush(func(ctx context.Context, _ PushEvent) error {
		attempts <- DeliveryAttempt(ctx)
		if runs.Add(1) == 1 {
			return errors.New("transient")
		}
		return nil
	})
	h.Start()
	deliverPush(t, h, "attempts-1")
	if first, second := <-attempts, <-attempts; first != 1 || second != 2 {
		t.Errorf("attempts seen = %d, %d, want 1, 2", first, second)
	}
}

func TestDeliverySubject(t *testing.T) {
	for _, c := range []struct{ event, body, want string }{
		{"push", `{"ref":"refs/heads/main","repository":{"id":7,"full_name":"Acme/App"}}`, "push:7:refs/heads/main"},
		{"push", `{"ref":"refs/heads/main","repository":{"full_name":"Acme/App"}}`, "push:acme/app:refs/heads/main"},
		{"pull_request", `{"action":"synchronize","number":5,"repository":{"id":7}}`, "pull_request:7#5"},
		{"pull_request", `{"action":"closed","number":5,"repository":{"id":7}}`, "pull_request:7#5"},
		// A label after a failed synchronize superseded it, and the preview never
		// got the new commit (#879).
		{"pull_request", `{"action":"labeled","number":5,"repository":{"id":7}}`, ""},
		{"installation", `{"action":"deleted","installation":{"id":42}}`, "installation:42"},
		{"installation", `{"action":"suspend","installation":{"id":42}}`, ""},
		{"push", `{"repository":{"id":7}}`, ""},
		{"push", `not json`, ""},
		{"ping", `{"zen":"x","repository":{"id":7}}`, ""},
	} {
		if got := deliverySubject(c.event, []byte(c.body)); got != c.want {
			t.Errorf("deliverySubject(%s, %s) = %q, want %q", c.event, c.body, got, c.want)
		}
	}
}

// crossedInbox answers that every claim crossed another worker's claim of the
// same subject, as two claims whose snapshots missed each other do, until the
// test clears it.
type crossedInbox struct {
	*memoryInbox
	crossed atomic.Bool
}

func (c *crossedInbox) Confirm(ctx context.Context, d ports.WebhookDelivery) (bool, error) {
	if c.crossed.Load() {
		return false, nil
	}
	return c.memoryInbox.Confirm(ctx, d)
}

// A claim that crossed another of its subject is given back before it runs, and
// the attempt is not counted.
func TestWebhook_AClaimThatCrossedAnotherOfItsSubjectIsGivenBack(t *testing.T) {
	inbox := &crossedInbox{memoryInbox: newMemoryInbox()}
	inbox.crossed.Store(true)
	attempts := make(chan int, 1)
	h := newInboxHandler(t.Context(), slog.Default(), inbox, Config{}).OnPush(func(ctx context.Context, _ PushEvent) error {
		attempts <- DeliveryAttempt(ctx)
		return nil
	})
	h.Start()
	deliverPush(t, h, "crossed-1")

	select {
	case got := <-attempts:
		t.Fatalf("a crossed claim ran (attempt %d), want it given back", got)
	case <-time.After(200 * time.Millisecond):
	}
	inbox.crossed.Store(false)
	if got := <-attempts; got != 1 {
		t.Errorf("the delivery ran as attempt %d, want 1: the crossed claims are not counted", got)
	}
}

// slowConfirmInbox answers a confirmation only after the claim's lease is spent,
// as a reply delayed on the network would, until the test lets it answer at once.
type slowConfirmInbox struct {
	*memoryInbox
	delay atomic.Int64
}

func (s *slowConfirmInbox) Confirm(ctx context.Context, d ports.WebhookDelivery) (bool, error) {
	time.Sleep(time.Duration(s.delay.Load()))
	return s.memoryInbox.Confirm(ctx, d)
}

// A claim confirmed after its lease ran out ran its delivery while another
// worker could already claim it (#879).
func TestWebhook_AClaimConfirmedTooLateToRunIsGivenBack(t *testing.T) {
	const lease = 300 * time.Millisecond
	inbox := &slowConfirmInbox{memoryInbox: newMemoryInbox()}
	inbox.delay.Store(int64(lease - lease/12)) // the lease is still live, but within the margin
	ran := make(chan struct{}, 4)
	h := newInboxHandler(t.Context(), slog.Default(), inbox, Config{Lease: lease}).OnPush(func(context.Context, PushEvent) error {
		ran <- struct{}{}
		return nil
	})
	h.Start()
	deliverPush(t, h, "late-1")

	select {
	case <-ran:
		t.Fatal("a claim confirmed within its lease margin ran")
	case <-time.After(3 * lease):
	}
	inbox.delay.Store(0)
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("the delivery never ran once confirmations came back in time")
	}
}

// The pods report how long the oldest pending delivery has waited, which the
// backlog alert reads: with every worker busy, the waiting ones show (#879).
func TestWebhook_TheAgeOfTheOldestPendingDeliveryIsReported(t *testing.T) {
	metrics.GitHubWebhookInboxOldestPending.Set(0)
	metrics.GitHubWebhookInboxPending.Set(0)
	inbox := newMemoryInbox()
	release := make(chan struct{})
	h := newInboxHandler(t.Context(), slog.Default(), inbox, Config{Workers: 1, CountEvery: 10 * time.Millisecond}).OnPush(func(ctx context.Context, _ PushEvent) error {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	})
	h.Start()
	t.Cleanup(func() { close(release) })
	deliverPushTo(t, h, "age-1", "refs/heads/a")
	deliverPushTo(t, h, "age-2", "refs/heads/b")

	deadline := time.Now().Add(3 * time.Second)
	for {
		age := testutil.ToFloat64(metrics.GitHubWebhookInboxOldestPending)
		pending := testutil.ToFloat64(metrics.GitHubWebhookInboxPending)
		if age >= 0.1 && pending >= 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("oldest pending = %vs with %v pending, want the waiting delivery's age", age, pending)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
