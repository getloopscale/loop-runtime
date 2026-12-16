// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"

	"github.com/getloopscale/contracts/serviceauth"
)

// storeFront passes the store's TLS connections on and loses them where a test says, as the
// emulator's listener does with an idle one and ElastiCache does in a failover (#610).
type storeFront struct {
	net.Listener
	upstream string

	mu    sync.Mutex
	conns []net.Conn
	// loseAnswer delivers the next request to the store and closes the connection in place
	// of its answer.
	loseAnswer atomic.Bool
}

func newStoreFront(t *testing.T, upstream string) *storeFront {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	front := &storeFront{Listener: listener, upstream: upstream}
	t.Cleanup(func() { _ = listener.Close(); front.closeConnections() })
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go front.serve(client)
		}
	}()
	return front
}

func (f *storeFront) serve(client net.Conn) {
	defer func() { _ = client.Close() }()
	server, err := net.Dial("tcp", f.upstream)
	if err != nil {
		return
	}
	defer func() { _ = server.Close() }()
	f.mu.Lock()
	f.conns = append(f.conns, client)
	f.mu.Unlock()

	var lose atomic.Bool
	go func() {
		defer func() { _ = client.Close() }()
		buf := make([]byte, 64<<10)
		for {
			n, err := server.Read(buf)
			if err != nil || lose.Load() {
				return
			}
			if _, err := client.Write(buf[:n]); err != nil {
				return
			}
		}
	}()
	buf := make([]byte, 64<<10)
	for {
		n, err := client.Read(buf)
		if err != nil {
			return
		}
		if f.loseAnswer.CompareAndSwap(true, false) {
			lose.Store(true)
		}
		if _, err := server.Write(buf[:n]); err != nil {
			return
		}
	}
}

func (f *storeFront) closeConnections() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, conn := range f.conns {
		_ = conn.Close()
	}
	f.conns = nil
}

func TestServiceAuthNonceStoreAcceptsARequestOnceWhenItsConnectionIsLost(t *testing.T) {
	serverTLS, caFile := storeCertificate(t)
	for name, lose := range map[string]func(*storeFront){
		"before the store records the nonce": func(f *storeFront) { f.closeConnections() },
		"after the store records the nonce":  func(f *storeFront) { f.loseAnswer.Store(true) },
	} {
		t.Run(name, func(t *testing.T) {
			srv := miniredis.NewMiniRedis()
			if err := srv.StartTLS(serverTLS); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(srv.Close)
			front := newStoreFront(t, srv.Addr())
			t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_CA_FILE", caFile)
			t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_ADDR", front.Addr().String())
			store, err := setupServiceAuthNonceStore(quietLogger())
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_ADDR", srv.Addr())
			replica, err := setupServiceAuthNonceStore(quietLogger())
			if err != nil {
				t.Fatal(err)
			}
			// A burst leaves as many idle connections as the pool keeps.
			var burst sync.WaitGroup
			for i := range 30 {
				burst.Go(func() {
					if err := store.Claim(t.Context(), "u", fmt.Sprint("warm-", i)); err != nil {
						t.Errorf("claim before the loss: %v", err)
					}
				})
			}
			burst.Wait()

			lose(front)
			if err := store.Claim(t.Context(), "u", "nonce"); err != nil {
				t.Fatalf("the first use is refused: %v", err)
			}
			if err := store.Claim(t.Context(), "u", "nonce"); !errors.Is(err, serviceauth.ErrNonceReused) {
				t.Errorf("a replay to the same replica returned %v, want ErrNonceReused", err)
			}
			if err := replica.Claim(t.Context(), "u", "nonce"); !errors.Is(err, serviceauth.ErrNonceReused) {
				t.Errorf("a replay to another replica returned %v, want ErrNonceReused", err)
			}
		})
	}
}

func TestServiceAuthNonceStoreRefusesWhileTheStoreIsDown(t *testing.T) {
	serverTLS, caFile := storeCertificate(t)
	srv := miniredis.NewMiniRedis()
	if err := srv.StartTLS(serverTLS); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_ADDR", srv.Addr())
	t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_CA_FILE", caFile)
	store, err := setupServiceAuthNonceStore(quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	srv.Close()
	if err := store.Claim(t.Context(), "u", "nonce"); err == nil || errors.Is(err, serviceauth.ErrNonceReused) {
		t.Errorf("claim returned %v, want the store's failure", err)
	}
}
