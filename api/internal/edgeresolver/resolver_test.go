// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package edgeresolver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// fakeStore is the routes store: its entries, and the error a read fails with. A failed
// read still returns what it holds, as a store that fails halfway might, so a resolver
// that used the entries of a failed read would show it.
type fakeStore struct {
	mu      sync.Mutex
	entries map[string]string
	err     error
}

func (f *fakeStore) Entries(context.Context) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]string, len(f.entries))
	for k, v := range f.entries {
		out[k] = v
	}
	return out, f.err
}

func (f *fakeStore) set(entries map[string]string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries, f.err = entries, err
}

// clock is a time the test moves.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newTestResolver(t *testing.T, store Store) (*Resolver, *clock) {
	t.Helper()
	c := &clock{t: time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC)}
	r, err := New(Config{Store: store, MaxAge: time.Hour, Now: c.now, Registerer: prometheus.NewRegistry()})
	if err != nil {
		t.Fatal(err)
	}
	return r, c
}

// ask asks the resolver's /ask for a host and returns the status and the cell header.
func ask(t *testing.T, r *Resolver, host string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ask?domain="+host, nil))
	return rec.Code, rec.Header().Get(CellHeader)
}

const shopRoute = `{"cellId":"cell-1"}`

// The API publishes a custom domain to the routes store only once it is active, and the
// certificate is obtained after that. The resolver answers the edge's question, for a
// certificate as for a request, from the store alone: an active domain gets its cell, and a
// domain still provisioning, which the store does not hold, is refused.
func TestTheResolverAllowsAnActiveDomainAndRefusesOneStillProvisioning(t *testing.T) {
	store := &fakeStore{entries: map[string]string{"route:shop.customer.com": shopRoute, "origin:cell-1": "alb-cell-1"}}
	r, _ := newTestResolver(t, store)
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	if code, cell := ask(t, r, "shop.customer.com"); code != http.StatusOK || cell != "cell-1" {
		t.Errorf("active domain: %d %q, want 200 and cell-1", code, cell)
	}
	if code, cell := ask(t, r, "Shop.Customer.COM."); code != http.StatusOK || cell != "cell-1" {
		t.Errorf("the same host in another case and with a trailing dot: %d %q, want 200 and cell-1", code, cell)
	}
	if code, _ := ask(t, r, "new.customer.com"); code != http.StatusNotFound {
		t.Errorf("domain still provisioning: %d, want 404", code)
	}
	if code, _ := ask(t, r, ""); code != http.StatusBadRequest {
		t.Errorf("no domain: %d, want 400", code)
	}
}

// (a) A domain the customer removed leaves the store, and the next read takes it out of the
// index: with the store answering, it stops being served within one refresh.
func TestARemovedDomainStopsBeingServedAtTheNextRead(t *testing.T) {
	store := &fakeStore{entries: map[string]string{"route:shop.customer.com": shopRoute}}
	r, c := newTestResolver(t, store)
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	store.set(map[string]string{}, nil)
	c.t = c.t.Add(DefaultInterval)
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code, _ := ask(t, r, "shop.customer.com"); code != http.StatusNotFound {
		t.Fatalf("removed domain: %d, want 404 after the next read", code)
	}
}

// (b) While the store cannot be read, the last good index keeps serving, for at most MaxAge
// after it was read. Past that the resolver refuses every host: an index that old may still
// hold a domain its customer removed.
func TestTheLastGoodIndexServesForAtMostItsMaximumAge(t *testing.T) {
	store := &fakeStore{entries: map[string]string{"route:shop.customer.com": shopRoute}}
	r, c := newTestResolver(t, store)
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	store.set(nil, errors.New("the store is down"))

	c.t = c.t.Add(59 * time.Minute)
	if err := r.Refresh(context.Background()); err == nil {
		t.Fatal("a failed read reported no error")
	}
	if code, cell := ask(t, r, "shop.customer.com"); code != http.StatusOK || cell != "cell-1" {
		t.Errorf("59 minutes into the outage: %d %q, want the last good index's cell-1", code, cell)
	}

	c.t = c.t.Add(time.Minute + time.Second)
	if code, _ := ask(t, r, "shop.customer.com"); code != http.StatusServiceUnavailable {
		t.Errorf("past the maximum age: %d, want 503", code)
	}

	store.set(map[string]string{"route:shop.customer.com": shopRoute}, nil)
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code, _ := ask(t, r, "shop.customer.com"); code != http.StatusOK {
		t.Errorf("after the store is back: %d, want 200", code)
	}
}

// Before its first good read the resolver has no index, and refuses everything.
func TestTheResolverRefusesEverythingBeforeItsFirstRead(t *testing.T) {
	r, _ := newTestResolver(t, &fakeStore{err: errors.New("the store is down")})
	_ = r.Refresh(context.Background())
	if code, _ := ask(t, r, "shop.customer.com"); code != http.StatusServiceUnavailable {
		t.Fatalf("no index yet: %d, want 503", code)
	}
}

// (c) The index's age is a metric: the time since the last good read, which an alert
// compares with five minutes.
func TestTheIndexAgeMetricFollowsTheLastGoodRead(t *testing.T) {
	store := &fakeStore{entries: map[string]string{"route:shop.customer.com": shopRoute}}
	reg := prometheus.NewRegistry()
	c := &clock{t: time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC)}
	r, err := New(Config{Store: store, MaxAge: time.Hour, Now: c.now, Registerer: reg})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	store.set(nil, errors.New("the store is down"))
	c.t = c.t.Add(7 * time.Minute)
	_ = r.Refresh(context.Background())

	if got := testutil.ToFloat64(r.ageGauge); got != 7*60 {
		t.Fatalf("%s = %v, want 420 seconds since the last good read", IndexAgeMetric, got)
	}
	if n, err := testutil.GatherAndCount(reg, IndexAgeMetric); err != nil || n != 1 {
		t.Fatalf("%s registered %d times (%v), want once", IndexAgeMetric, n, err)
	}
}

// A store entry the resolver cannot read fails the refresh and keeps the last good index:
// a half-read store would drop domains without a word.
func TestAnUnreadableEntryKeepsTheLastGoodIndex(t *testing.T) {
	store := &fakeStore{entries: map[string]string{"route:shop.customer.com": shopRoute}}
	r, _ := newTestResolver(t, store)
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	store.set(map[string]string{"route:shop.customer.com": "{"}, nil)
	if err := r.Refresh(context.Background()); err == nil {
		t.Fatal("an unreadable entry reported no error")
	}
	if code, _ := ask(t, r, "shop.customer.com"); code != http.StatusOK {
		t.Fatalf("after an unreadable read: %d, want the last good index's 200", code)
	}
}

// While the store cannot be read the resolver only ever serves the last good index, which
// no write reaches: a host published or moved during the outage is not served, so another
// tenant cannot take over a removed host through a stale index.
func TestWhileTheStoreIsDownNoNewEntryIsAccepted(t *testing.T) {
	store := &fakeStore{entries: map[string]string{"route:shop.customer.com": shopRoute}}
	r, c := newTestResolver(t, store)
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	store.set(map[string]string{
		"route:shop.customer.com": `{"cellId":"cell-0"}`,
		"route:new.customer.com":  shopRoute,
	}, errors.New("the store is down"))
	for minute := 0; minute < 60; minute += 10 {
		c.t = c.t.Add(10 * time.Minute)
		_ = r.Refresh(context.Background())
		if code, _ := ask(t, r, "new.customer.com"); code != http.StatusNotFound && code != http.StatusServiceUnavailable {
			t.Fatalf("%d minutes into the outage a host published during it answered %d", minute+10, code)
		}
		if _, cell := ask(t, r, "shop.customer.com"); cell == "cell-0" {
			t.Fatalf("%d minutes into the outage a host moved during it was served on its new cell", minute+10)
		}
	}
}

// /healthz says whether the resolver can answer: 200 with an index younger than the maximum
// age, 503 without one, so a supervisor can tell a resolver that refuses everything.
func TestHealthReportsWhetherTheIndexCanBeTrusted(t *testing.T) {
	store := &fakeStore{err: errors.New("the store is down")}
	r, c := newTestResolver(t, store)
	health := func() int {
		rec := httptest.NewRecorder()
		r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		return rec.Code
	}
	_ = r.Refresh(context.Background())
	if got := health(); got != http.StatusServiceUnavailable {
		t.Fatalf("no index yet: /healthz %d, want 503", got)
	}
	store.set(map[string]string{}, nil)
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := health(); got != http.StatusOK {
		t.Fatalf("fresh index: /healthz %d, want 200", got)
	}
	c.t = c.t.Add(time.Hour + time.Second)
	if got := health(); got != http.StatusServiceUnavailable {
		t.Fatalf("index past the maximum age: /healthz %d, want 503", got)
	}
}
