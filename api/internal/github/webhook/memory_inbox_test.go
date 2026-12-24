// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package webhook

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// memoryInbox imitates github_webhook_deliveries (migration 000103): the delivery
// id is unique, a claim takes the oldest due delivery no live lease holds among
// the latest of each subject while no other delivery of the subject is held,
// older pending deliveries of a subject are superseded, and every write names
// the current lease token or changes nothing. The Postgres
// store is held to the same rules in tests/integration/github_webhook_inbox_test.go.
type memoryInbox struct {
	mu        sync.Mutex
	now       func() time.Time
	rows      map[string]*memoryDelivery
	tokens    int
	seq       int
	acceptErr error
	extendErr error
	// extendHangs makes every lease renewal wait for its context, as one stuck on
	// the database does; extendIgnoresContext makes it wait for unhang instead,
	// as a store that does not give up on its context would.
	extendHangs          bool
	extendIgnoresContext bool
	unhang               chan struct{}
}

type memoryDelivery struct {
	id, eventType, subject, state, token, lastError string
	payload                                         []byte
	attempts, seq                                   int
	received, next, leaseUntil                      time.Time
}

func newMemoryInbox() *memoryInbox {
	return &memoryInbox{now: time.Now, rows: map[string]*memoryDelivery{}}
}

func (m *memoryInbox) Accept(_ context.Context, id, eventType, subject string, payload []byte) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.acceptErr != nil {
		return false, m.acceptErr
	}
	if _, ok := m.rows[id]; ok {
		return false, nil
	}
	now := m.now()
	m.seq++
	m.rows[id] = &memoryDelivery{id: id, eventType: eventType, subject: subject, state: "pending", payload: payload, received: now, next: now, seq: m.seq}
	return true, nil
}

// leased is a pending delivery a live lease holds.
func (r *memoryDelivery) leased(now time.Time) bool {
	return r.state == "pending" && r.token != "" && !r.leaseUntil.Before(now)
}

// replaced reports whether a later delivery of r's subject was received.
func (m *memoryInbox) replaced(r *memoryDelivery) bool {
	if r.subject == "" {
		return false
	}
	for _, o := range m.rows {
		if o.subject == r.subject && o.seq > r.seq {
			return true
		}
	}
	return false
}

func (m *memoryInbox) Supersede(context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	var n int64
	for _, r := range m.rows {
		if r.state == "pending" && !r.leased(now) && m.replaced(r) {
			r.state, r.payload, r.token = "superseded", nil, ""
			n++
		}
	}
	return n, nil
}

func (m *memoryInbox) Claim(_ context.Context, lease time.Duration) (*ports.WebhookDelivery, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	var due []*memoryDelivery
	for _, r := range m.rows {
		if r.state == "pending" && !r.next.After(now) && !r.leased(now) && !m.replaced(r) && !m.subjectHeld(r, now) {
			due = append(due, r)
		}
	}
	if len(due) == 0 {
		return nil, nil
	}
	sort.Slice(due, func(i, j int) bool { return due[i].next.Before(due[j].next) })
	r := due[0]
	m.tokens++
	r.token = fmt.Sprintf("token-%d", m.tokens)
	r.leaseUntil = now.Add(lease)
	r.attempts++
	return &ports.WebhookDelivery{ID: r.id, EventType: r.eventType, Payload: r.payload, Attempts: r.attempts, LeaseToken: r.token}, nil
}

// subjectHeld reports whether another delivery of r's subject is held.
func (m *memoryInbox) subjectHeld(r *memoryDelivery, now time.Time) bool {
	if r.subject == "" {
		return false
	}
	for _, o := range m.rows {
		if o != r && o.subject == r.subject && o.leased(now) {
			return true
		}
	}
	return false
}

// held returns the row d names while d's claim is the current one.
func (m *memoryInbox) held(d ports.WebhookDelivery) *memoryDelivery {
	r, ok := m.rows[d.ID]
	if !ok || r.state != "pending" || r.token != d.LeaseToken {
		return nil
	}
	return r
}

func (m *memoryInbox) Confirm(_ context.Context, d ports.WebhookDelivery) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.held(d)
	now := m.now()
	if r == nil || r.leaseUntil.Before(now) {
		return false, nil
	}
	return !m.replaced(r) && !m.subjectHeld(r, now), nil
}

func (m *memoryInbox) Extend(ctx context.Context, d ports.WebhookDelivery, lease time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.extendErr != nil {
		return false, m.extendErr
	}
	if m.extendHangs {
		m.mu.Unlock()
		if m.extendIgnoresContext {
			<-m.unhang
		} else {
			<-ctx.Done()
		}
		m.mu.Lock()
		return false, ctx.Err()
	}
	r := m.held(d)
	if r == nil {
		return false, nil
	}
	r.leaseUntil = m.now().Add(lease)
	return true, nil
}

func (m *memoryInbox) Complete(_ context.Context, d ports.WebhookDelivery) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.held(d)
	if r == nil {
		return false, nil
	}
	r.state, r.payload, r.token, r.lastError = "completed", nil, "", ""
	return true, nil
}

func (m *memoryInbox) Retry(_ context.Context, d ports.WebhookDelivery, next time.Time, lastError string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.held(d)
	if r == nil {
		return false, nil
	}
	r.next, r.lastError, r.token = next, lastError, ""
	return true, nil
}

func (m *memoryInbox) Release(_ context.Context, d ports.WebhookDelivery) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.held(d)
	if r == nil {
		return false, nil
	}
	r.attempts = max(r.attempts-1, 0)
	r.next, r.token = m.now(), ""
	return true, nil
}

func (m *memoryInbox) Bury(_ context.Context, d ports.WebhookDelivery, lastError string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.held(d)
	if r == nil {
		return false, nil
	}
	r.state, r.lastError, r.token = "dead", lastError, ""
	return true, nil
}

func (m *memoryInbox) Counts(context.Context) (ports.WebhookInboxCounts, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var c ports.WebhookInboxCounts
	now := m.now()
	for _, r := range m.rows {
		switch r.state {
		case "pending":
			c.Pending++
			c.OldestPending = max(c.OldestPending, now.Sub(r.received))
		case "dead":
			c.Dead++
		}
	}
	return c, nil
}

// setExtendErr makes every lease renewal fail with err from now on.
func (m *memoryInbox) setExtendErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.extendErr = err
}

// seed records a pending delivery that has already been claimed attempts times,
// as the inbox holds one whose attempts ended with no outcome recorded.
func (m *memoryInbox) seed(id, eventType, subject string, payload []byte, attempts int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.seq++
	m.rows[id] = &memoryDelivery{id: id, eventType: eventType, subject: subject, state: "pending", payload: payload, attempts: attempts, received: now, next: now, seq: m.seq}
}

// row returns a copy of the delivery's row.
func (m *memoryInbox) row(id string) memoryDelivery {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.rows[id]; ok {
		return *r
	}
	return memoryDelivery{}
}

// newInboxHandler is a handler over inbox whose workers stop when lifetime
// ends. The caller registers its callbacks and then calls Start. A short poll
// keeps the tests fast; every other rule is the default.
func newInboxHandler(lifetime context.Context, logger *slog.Logger, inbox ports.WebhookInbox, cfg Config) *Handler {
	if cfg.PollEvery == 0 {
		cfg.PollEvery = 20 * time.Millisecond
	}
	return NewHandler(lifetime, testSecret, logger, inbox, cfg)
}

// newTestHandler is a handler over a fresh in-memory inbox for the life of the test.
func newTestHandler(t *testing.T, logger *slog.Logger) *Handler {
	t.Helper()
	return newInboxHandler(t.Context(), logger, newMemoryInbox(), Config{})
}
