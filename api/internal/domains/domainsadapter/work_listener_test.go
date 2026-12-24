// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package domainsadapter

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// scriptedConn delivers the notifications sent on its channel, and fails once it is closed
// by the test, as a connection the server dropped.
type scriptedConn struct {
	notes  chan *pgconn.Notification
	broken chan struct{}
	closed bool
	mu     sync.Mutex
}

func newScriptedConn() *scriptedConn {
	return &scriptedConn{notes: make(chan *pgconn.Notification), broken: make(chan struct{})}
}

func (c *scriptedConn) WaitForNotification(ctx context.Context) (*pgconn.Notification, error) {
	select {
	case n := <-c.notes:
		return n, nil
	case <-c.broken:
		return nil, errors.New("connection reset by peer")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *scriptedConn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *scriptedConn) Close(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}

type workCounter struct {
	mu sync.Mutex
	n  int
}

func (w *workCounter) add() { w.mu.Lock(); w.n++; w.mu.Unlock() }
func (w *workCounter) get() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.n
}

// Each notification is a scan, and so is each start of listening: a domain marked while
// the listener was not listening would otherwise wait for the provisioner's interval.
func TestWorkListener_WakesOnEachNotificationAndOnEachStartOfListening(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, second := newScriptedConn(), newScriptedConn()
		conns := []*scriptedConn{first, second}
		attempts := &workCounter{}
		work := &workCounter{}
		l := &WorkListener{
			connect: func(context.Context) (notificationConn, error) {
				attempts.add()
				if attempts.get() == 2 { // the database is away once
					return nil, errors.New("connection refused")
				}
				c := conns[0]
				conns = conns[1:]
				return c, nil
			},
			onWork: work.add,
			logger: slog.Default(),
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); l.Start(ctx) }()

		synctest.Wait()
		if got := work.get(); got != 1 {
			t.Fatalf("after listening started, %d scans were requested, want 1", got)
		}
		first.notes <- &pgconn.Notification{Channel: DomainWorkChannel, Payload: "example.com"}
		synctest.Wait()
		if got := work.get(); got != 2 {
			t.Fatalf("after a notification, %d scans in all, want 2", got)
		}

		close(first.broken)
		synctest.Wait()
		if !first.isClosed() {
			t.Error("the dropped connection was not closed")
		}
		time.Sleep(time.Minute) // past the backoff of the refused attempt
		synctest.Wait()
		if got := attempts.get(); got != 3 {
			t.Fatalf("connected %d times, want 3: a drop and a refusal, then listening again", got)
		}
		if got := work.get(); got != 3 {
			t.Fatalf("after listening again, %d scans in all, want 3", got)
		}
		second.notes <- &pgconn.Notification{Channel: DomainWorkChannel, Payload: "example.com"}
		synctest.Wait()
		if got := work.get(); got != 4 {
			t.Fatalf("after a notification on the new connection, %d scans in all, want 4", got)
		}

		cancel()
		<-done
		if !second.isClosed() {
			t.Error("the connection was not closed on shutdown")
		}
	})
}

// The wait between attempts grows, so a database that stays away is not hammered, and
// stays bounded, so the listener comes back soon after the database does.
func TestWorkListener_BacksOffBetweenRefusedAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var at []time.Time
		l := &WorkListener{
			connect: func(context.Context) (notificationConn, error) {
				at = append(at, time.Now())
				return nil, errors.New("connection refused")
			},
			onWork: func() { t.Error("a scan was requested although the listener never listened") },
			logger: slog.Default(),
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		l.Start(ctx)

		var gaps []time.Duration
		for i := 1; i < len(at); i++ {
			gaps = append(gaps, at[i].Sub(at[i-1]))
		}
		want := []int{1, 2, 4, 8, 16, 30, 30}
		for i, w := range want {
			if i >= len(gaps) || gaps[i] != time.Duration(w)*time.Second {
				t.Fatalf("waits between attempts %v, want them to start %v seconds", gaps, want)
			}
		}
	})
}

// A connection that drops right after LISTEN, over and over, is not a connection that
// works: the waits keep growing, so each scan it asks for comes at most every 30 seconds.
func TestWorkListener_BacksOffWhenEachConnectionDropsAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var at []time.Time
		l := &WorkListener{
			connect: func(context.Context) (notificationConn, error) {
				at = append(at, time.Now())
				c := newScriptedConn()
				close(c.broken)
				return c, nil
			},
			onWork: func() {},
			logger: slog.Default(),
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		l.Start(ctx)

		var gaps []time.Duration
		for i := 1; i < len(at); i++ {
			gaps = append(gaps, at[i].Sub(at[i-1]))
		}
		want := []int{1, 2, 4, 8, 16, 30, 30}
		for i, w := range want {
			if i >= len(gaps) || gaps[i] != time.Duration(w)*time.Second {
				t.Fatalf("waits between connections that dropped at once %v, want them to start %v seconds", gaps, want)
			}
		}
	})
}
