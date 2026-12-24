// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package webhook

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newInboxTestHandler is the handler the delivery tests drive.
func newInboxTestHandler(t *testing.T, lifetime context.Context) *Handler {
	t.Helper()
	return newInboxHandler(lifetime, slog.Default(), newMemoryInbox(), Config{})
}

func deliverPush(t *testing.T, h *Handler, deliveryID string) int {
	t.Helper()
	return deliverPushTo(t, h, deliveryID, "refs/heads/main")
}

// deliverPushTo delivers a push to ref of acme/app; each ref is a subject of its own.
func deliverPushTo(t *testing.T, h *Handler, deliveryID, ref string) int {
	t.Helper()
	return deliver(t, h, deliveryID, "push", `{"ref":"`+ref+`","after":"abc","repository":{"id":7,"full_name":"acme/app","default_branch":"main"}}`)
}

func deliver(t *testing.T, h *Handler, deliveryID, eventType, body string) int {
	t.Helper()
	req := httptest.NewRequest("POST", "/webhooks/github", strings.NewReader(body))
	req.Header.Set(signatureHeader, sign(body, testSecret))
	req.Header.Set(eventHeader, eventType)
	req.Header.Set(deliveryHeader, deliveryID)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w.Code
}

// GitHub sends a delivery again when it saw no answer, and anyone can ask it to
// redeliver one. Each copy used to start its own deploy (#879).
func TestWebhook_ARedeliveredDeliveryRunsOnce(t *testing.T) {
	lifetime, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	var runs atomic.Int32
	h := newInboxTestHandler(t, lifetime).OnPush(func(context.Context, PushEvent) error {
		runs.Add(1)
		return nil
	})
	h.Start()

	for range 3 {
		if code := deliverPush(t, h, "delivery-1"); code != 200 {
			t.Fatalf("delivery answered %d, want 200", code)
		}
	}

	waitFor(t, func() bool { return runs.Load() >= 1 })
	time.Sleep(200 * time.Millisecond) // a second run, if any, has had its chance
	if got := runs.Load(); got != 1 {
		t.Errorf("the push handler ran %d times for one delivery, want 1", got)
	}
}

// Every delivery started a goroutine of its own, with nothing to bound how many
// deploys a burst of pushes ran at once in one pod (#879).
func TestWebhook_NoMoreDeliveriesRunAtOnceThanTheWorkers(t *testing.T) {
	lifetime, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	release := make(chan struct{})
	var running, peak, done atomic.Int32
	h := newInboxTestHandler(t, lifetime).OnPush(func(context.Context, PushEvent) error {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		<-release
		running.Add(-1)
		done.Add(1)
		return nil
	})
	h.Start()

	const deliveries = DefaultWorkers + 1
	var wg sync.WaitGroup
	for i := range deliveries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			deliverPushTo(t, h, fmt.Sprintf("burst-%d", i), fmt.Sprintf("refs/heads/branch-%d", i))
		}()
	}
	wg.Wait()
	waitFor(t, func() bool { return running.Load() >= DefaultWorkers })
	time.Sleep(200 * time.Millisecond) // one more would have started by now
	if got := peak.Load(); got > DefaultWorkers {
		t.Errorf("%d deliveries ran at once, want at most %d", got, DefaultWorkers)
	}
	close(release)
	waitFor(t, func() bool { return done.Load() == deliveries })
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 5s")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func fastRetries() Config {
	return Config{RetryBase: 10 * time.Millisecond, RetryMax: 20 * time.Millisecond, MaxAttempts: 3}
}

// A handler that fails is run again later; the delivery is done once it succeeds.
func TestWebhook_AFailedDeliveryIsRetriedUntilItSucceeds(t *testing.T) {
	inbox := newMemoryInbox()
	var runs atomic.Int32
	h := newInboxHandler(t.Context(), slog.Default(), inbox, fastRetries()).OnPush(func(context.Context, PushEvent) error {
		if runs.Add(1) == 1 {
			return errors.New("GitHub answered 502")
		}
		return nil
	})
	h.Start()

	deliverPush(t, h, "retry-1")

	waitFor(t, func() bool { return inbox.row("retry-1").state == "completed" })
	if r := inbox.row("retry-1"); r.attempts != 2 || runs.Load() != 2 {
		t.Errorf("attempts = %d, runs = %d; want 2 and 2", r.attempts, runs.Load())
	}
}

// After MaxAttempts the delivery is given up on, kept with its error, and never run again.
func TestWebhook_ADeliveryThatKeepsFailingIsBuried(t *testing.T) {
	inbox := newMemoryInbox()
	var runs atomic.Int32
	h := newInboxHandler(t.Context(), slog.Default(), inbox, fastRetries()).OnPush(func(context.Context, PushEvent) error {
		runs.Add(1)
		return errors.New("the build plane refused the build")
	})
	h.Start()

	deliverPush(t, h, "dead-1")

	waitFor(t, func() bool { return inbox.row("dead-1").state == "dead" })
	time.Sleep(100 * time.Millisecond) // a run after burial, if any, has had its chance
	r := inbox.row("dead-1")
	if runs.Load() != 3 || !strings.Contains(r.lastError, "the build plane refused the build") || r.payload == nil {
		t.Errorf("runs = %d, row = %+v; want 3 runs and a dead row with its error and payload", runs.Load(), r)
	}
}

// A payload that does not decode reads the same on every attempt: it is buried at once.
func TestWebhook_AnUndecodablePayloadIsBuriedWithoutRetrying(t *testing.T) {
	inbox := newMemoryInbox()
	var runs atomic.Int32
	h := newInboxHandler(t.Context(), slog.Default(), inbox, fastRetries()).OnPush(func(context.Context, PushEvent) error {
		runs.Add(1)
		return nil
	})
	h.Start()
	body := `{"ref": 7}`
	req := httptest.NewRequest("POST", "/webhooks/github", strings.NewReader(body))
	req.Header.Set(signatureHeader, sign(body, testSecret))
	req.Header.Set(eventHeader, "push")
	req.Header.Set(deliveryHeader, "garbled-1")
	h.ServeHTTP(httptest.NewRecorder(), req)

	waitFor(t, func() bool { return inbox.row("garbled-1").state == "dead" })
	if r := inbox.row("garbled-1"); r.attempts != 1 || runs.Load() != 0 {
		t.Errorf("attempts = %d, runs = %d; want one attempt and no handler run", r.attempts, runs.Load())
	}
}

// A delivery the inbox could not record is not acknowledged: GitHub shows it as
// failed and it can be redelivered. It used to get its 200 either way.
func TestWebhook_ADeliveryTheInboxCannotRecordIsAnswered503(t *testing.T) {
	inbox := newMemoryInbox()
	inbox.acceptErr = errors.New("connection refused")
	h := newInboxHandler(t.Context(), slog.Default(), inbox, Config{})

	if code := deliverPush(t, h, "lost-1"); code != 503 {
		t.Errorf("delivery answered %d, want 503", code)
	}
}

// A copy of a recorded delivery is answered 200 and says so.
func TestWebhook_ACopyOfARecordedDeliveryIsAcknowledgedAsDuplicate(t *testing.T) {
	h := newInboxHandler(t.Context(), slog.Default(), newMemoryInbox(), Config{})
	body := `{"ref":"refs/heads/main"}`
	send := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/webhooks/github", strings.NewReader(body))
		req.Header.Set(signatureHeader, sign(body, testSecret))
		req.Header.Set(eventHeader, "push")
		req.Header.Set(deliveryHeader, "copy-1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	first, second := send(), send()

	if first.Code != 200 || strings.Contains(first.Body.String(), "duplicate") {
		t.Errorf("first copy = %d %s, want 200 without duplicate", first.Code, first.Body)
	}
	if second.Code != 200 || !strings.Contains(second.Body.String(), `"duplicate":true`) {
		t.Errorf("second copy = %d %s, want 200 with duplicate", second.Code, second.Body)
	}
}

// A delivery without an id cannot be deduplicated, so it is refused.
func TestWebhook_ADeliveryWithoutAnIDIsRefused(t *testing.T) {
	h := newInboxHandler(t.Context(), slog.Default(), newMemoryInbox(), Config{})

	if code := deliverPush(t, h, ""); code != 400 {
		t.Errorf("delivery without an id answered %d, want 400", code)
	}
}

// The server stopping in the middle of a delivery gives it back without
// counting the attempt, so the next pod runs it at once.
func TestWebhook_ShutdownGivesTheDeliveryBackUncounted(t *testing.T) {
	lifetime, stop := context.WithCancel(context.Background())
	inbox := newMemoryInbox()
	started := make(chan struct{})
	h := newInboxHandler(lifetime, slog.Default(), inbox, Config{}).OnPush(func(ctx context.Context, _ PushEvent) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	h.Start()
	deliverPush(t, h, "stopping-1")
	<-started

	stop()

	waitFor(t, func() bool { r := inbox.row("stopping-1"); return r.token == "" })
	if r := inbox.row("stopping-1"); r.state != "pending" || r.attempts != 0 {
		t.Errorf("row after shutdown = %+v, want pending with 0 attempts", r)
	}
}

// A worker whose lease was taken over stops its attempt and records nothing:
// the delivery belongs to the new claim.
func TestWebhook_ALostLeaseCancelsTheAttemptAndRecordsNothing(t *testing.T) {
	inbox := newMemoryInbox()
	started := make(chan struct{})
	h := newInboxHandler(t.Context(), slog.Default(), inbox, Config{Lease: 60 * time.Millisecond, PollEvery: time.Hour}).OnPush(func(ctx context.Context, _ PushEvent) error {
		close(started)
		<-ctx.Done()
		return nil // a handler that ends as if it succeeded
	})
	h.Start()
	deliverPush(t, h, "taken-1")
	<-started

	// Another worker's claim: the token changes under the running attempt.
	inbox.mu.Lock()
	inbox.rows["taken-1"].token = "token-other"
	inbox.mu.Unlock()

	time.Sleep(150 * time.Millisecond) // past one renewal
	if r := inbox.row("taken-1"); r.state != "pending" || r.token != "token-other" {
		t.Errorf("row = %+v, want still pending under the other claim", r)
	}
}
