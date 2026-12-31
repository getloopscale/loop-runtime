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
	"github.com/redis/go-redis/v9"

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
	// dieAtFirstRequest is how many of the next connections finish their TLS handshake and
	// are closed when their first request arrives, before it reaches the store: a node that
	// accepts and goes away, as the old primary does in a failover.
	dieAtFirstRequest atomic.Int32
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

	var requests *tlsRecords
	if f.dieAtFirstRequest.Add(-1) >= 0 {
		requests = &tlsRecords{}
	} else {
		f.dieAtFirstRequest.Add(1)
	}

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
		if requests != nil {
			// TLS 1.3 sends the client's Finished as the first application-data record and
			// the first request as the second; forward up to the second and close.
			if cut := requests.beforeNth(buf[:n], 2); cut >= 0 {
				_, _ = server.Write(buf[:cut])
				return
			}
		}
		if _, err := server.Write(buf[:n]); err != nil {
			return
		}
	}
}

// tlsRecords follows the record headers of one direction of a TLS stream.
type tlsRecords struct {
	header  []byte
	left    int // bytes of the current record's body still to come
	appSeen int
}

// beforeNth returns the offset in chunk where the nth application-data record starts, or -1
// if it does not start in chunk.
func (r *tlsRecords) beforeNth(chunk []byte, nth int) int {
	for i := 0; i < len(chunk); {
		if r.left > 0 {
			step := min(r.left, len(chunk)-i)
			r.left -= step
			i += step
			continue
		}
		start := i - len(r.header)
		for len(r.header) < 5 && i < len(chunk) {
			r.header = append(r.header, chunk[i])
			i++
		}
		if len(r.header) < 5 {
			return -1
		}
		if r.header[0] == 0x17 {
			r.appSeen++
			if r.appSeen == nth {
				return max(start, 0)
			}
		}
		r.left = int(r.header[3])<<8 | int(r.header[4])
		r.header = r.header[:0]
	}
	return -1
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

// Every connection the pool can reach for is lost, the idle one and each one it dials while its
// retries last, and the request never reaches the store: the claim still goes through on a
// connection of its own, and is good for one use only.
func TestServiceAuthNonceStoreAcceptsARequestWhenEveryPooledConnectionIsLost(t *testing.T) {
	serverTLS, caFile := storeCertificate(t)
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

	front.closeConnections()
	front.dieAtFirstRequest.Store(nonceStoreRetries)
	if err := store.Claim(t.Context(), "u", "nonce"); err != nil {
		t.Fatalf("the first use is refused: %v", err)
	}
	if left := front.dieAtFirstRequest.Load(); left != 0 {
		t.Fatalf("%d of the connections meant to be lost were never dialled; the claim did not run out of its retries", left)
	}
	if err := store.Claim(t.Context(), "u", "nonce"); !errors.Is(err, serviceauth.ErrNonceReused) {
		t.Errorf("a replay returned %v, want ErrNonceReused", err)
	}
}

// watchFallbackClients records the clients the fallback builds.
func watchFallbackClients(t *testing.T) *[]*redis.Client {
	t.Helper()
	var built []*redis.Client
	original := newFallbackClient
	newFallbackClient = func(o *redis.Options) *redis.Client {
		c := original(o)
		built = append(built, c)
		return c
	}
	t.Cleanup(func() { newFallbackClient = original })
	return &built
}

// requireClosed fails unless every fallback client was closed after its try.
func requireClosed(t *testing.T, built []*redis.Client) {
	t.Helper()
	for i, c := range built {
		if err := c.Close(); !errors.Is(err, redis.ErrClosed) {
			t.Errorf("fallback client %d was left open (Close returned %v)", i, err)
		}
	}
}

func lostConnectionStore(t *testing.T) (*miniredis.Miniredis, *storeFront, serviceauth.NonceStore) {
	t.Helper()
	serverTLS, caFile := storeCertificate(t)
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
	return srv, front, store
}

// The claim reached the store and only its answer was lost, then every other pooled try died:
// the fresh try carries the same claim and is accepted, while another request with the same
// nonce, which is another claim, is still refused.
func TestServiceAuthNonceStoreAcceptsItsOwnClaimWhoseAnswerWasLost(t *testing.T) {
	built := watchFallbackClients(t)
	srv, front, store := lostConnectionStore(t)

	front.loseAnswer.Store(true)
	front.dieAtFirstRequest.Store(nonceStoreRetries)
	if err := store.Claim(t.Context(), "u", "nonce"); err != nil {
		t.Fatalf("the claim whose answer was lost is refused: %v", err)
	}
	if len(*built) != 1 {
		t.Fatalf("the fallback built %d clients, want 1", len(*built))
	}
	// One key: the lost answer's SET and the fresh try's SET are the same claim.
	if keys := srv.Keys(); len(keys) != 1 {
		t.Fatalf("the store holds %d keys, want the one claim: %v", len(keys), keys)
	}
	if err := store.Claim(t.Context(), "u", "nonce"); !errors.Is(err, serviceauth.ErrNonceReused) {
		t.Errorf("another request with the same nonce returned %v, want ErrNonceReused", err)
	}
	requireClosed(t, *built)
}

// With every connection lost, the fresh try runs once per command and its client is closed.
func TestServiceAuthNonceStoreTriesAFreshConnectionOnceAndClosesIt(t *testing.T) {
	built := watchFallbackClients(t)
	_, front, store := lostConnectionStore(t)

	front.closeConnections()
	front.dieAtFirstRequest.Store(1000)
	if err := store.Claim(t.Context(), "u", "nonce"); err == nil {
		t.Fatal("a claim with every connection lost succeeded")
	}
	if len(*built) != 1 {
		t.Errorf("the fallback built %d clients for one failed claim, want 1", len(*built))
	}
	if dialled := 1000 - front.dieAtFirstRequest.Load(); dialled != nonceStoreRetries+1 {
		t.Errorf("the claim dialled %d connections, want %d: one per pooled retry and one fresh try", dialled, nonceStoreRetries+1)
	}
	requireClosed(t, *built)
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
