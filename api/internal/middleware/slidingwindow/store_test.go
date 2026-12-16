// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package slidingwindow

import (
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newStore(t *testing.T, opts StoreOptions) (*Store, *miniredis.Miniredis) {
	t.Helper()
	srv := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: srv.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return NewStore(client, opts), srv
}

func TestStoreCounters_ShareOneCountAcrossInstances(t *testing.T) {
	clock := newClock()
	store, _ := newStore(t, StoreOptions{})
	a := store.Counter("write", 3, time.Minute, clock.now)
	b := store.Counter("write", 3, time.Minute, clock.now)

	for i, c := range []Limiter{a, b, a} {
		if d := c.Take("k"); !d.Allowed || d.Remaining != 2-i {
			t.Fatalf("request %d: %+v, want admitted with %d remaining", i+1, d, 2-i)
		}
	}
	if ok, reset := b.Allow("k"); ok || reset <= 0 {
		t.Fatalf("fourth request across two instances: admitted=%v reset=%v, want refused with a reset", ok, reset)
	}
}

func TestStoreCounters_KeepNamesAndKeysApart(t *testing.T) {
	clock := newClock()
	store, _ := newStore(t, StoreOptions{})
	write := store.Counter("write", 1, time.Minute, clock.now)
	read := store.Counter("read", 1, time.Minute, clock.now)

	if ok, _ := write.Allow("k"); !ok {
		t.Fatal("first write refused")
	}
	if ok, _ := read.Allow("k"); !ok {
		t.Error("a read was refused by the write count")
	}
	if ok, _ := write.Allow("other"); !ok {
		t.Error("another key was refused by k's count")
	}
}

func TestStoreCounter_BoundaryBurstIsWeightedByThePreviousWindow(t *testing.T) {
	clock := &fakeClock{t: time.Unix(0, 0).Add(1000 * time.Minute)} // the start of a window
	store, _ := newStore(t, StoreOptions{})
	c := store.Counter("write", 10, time.Minute, clock.now)
	for i := 0; i < 10; i++ {
		c.Allow("k")
	}

	clock.advance(time.Minute + time.Second)

	admitted := 0
	for i := 0; i < 10; i++ {
		if ok, _ := c.Allow("k"); ok {
			admitted++
		}
	}
	if admitted > 1 {
		t.Errorf("admitted %d right after the boundary; the previous window still overlaps ~98%%", admitted)
	}

	clock.advance(2 * time.Minute)
	if ok, _ := c.Allow("k"); !ok {
		t.Error("refused after two idle windows; nothing overlaps any more")
	}
}

func TestStoreCounter_ExhaustedOnlyReads(t *testing.T) {
	clock := newClock()
	store, srv := newStore(t, StoreOptions{})
	c := store.Counter("address", 1, time.Minute, clock.now)

	if exhausted, _ := c.Exhausted("k"); exhausted {
		t.Fatal("a key never seen is exhausted")
	}
	if keys := srv.Keys(); len(keys) != 0 {
		t.Fatalf("checking wrote %v to the store", keys)
	}
	c.Allow("k")
	if exhausted, reset := c.Exhausted("k"); !exhausted || reset <= 0 {
		t.Errorf("after the one allowed request: exhausted=%v reset=%v", exhausted, reset)
	}
}

func TestStoreCounter_CountsInMemoryAndReportsWhenTheStoreIsDown(t *testing.T) {
	clock := newClock()
	var failures []string
	store, srv := newStore(t, StoreOptions{OnError: func(name string, err error) {
		if err == nil || errors.Unwrap(err) == nil {
			t.Errorf("OnError got %v, want the wrapped store error", err)
		}
		failures = append(failures, name)
	}})
	c := store.Counter("write", 1, time.Minute, clock.now)
	srv.Close()

	if ok, _ := c.Allow("k"); !ok {
		t.Fatal("the first request was refused because the store is down")
	}
	if ok, _ := c.Allow("k"); ok {
		t.Error("the second request was admitted; the in-memory count should hold the limit")
	}
	if len(failures) != 2 || failures[0] != "write" {
		t.Errorf("OnError heard %v, want the write counter twice", failures)
	}
}
