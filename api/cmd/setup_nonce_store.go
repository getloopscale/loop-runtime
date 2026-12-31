// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/getloopscale/contracts/serviceauth"
)

const (
	// nonceStoreBootstrapTimeout bounds the PING at boot. A healthy store answers in
	// milliseconds; one that does not answer in time fails the boot.
	nonceStoreBootstrapTimeout = 2 * time.Second
	// nonceStoreRetries is how many times a claim is sent again after its connection fails.
	nonceStoreRetries = 3
	// nonceStoreIdleConns is how many idle connections the pool keeps.
	nonceStoreIdleConns = 2
	// sharedStoreMaxIdleTime retires an idle connection before the other side closes it: the
	// listener of staging's emulator does so at 5 minutes (#610).
	sharedStoreMaxIdleTime = 4 * time.Minute
	// nonceStoreRequestTimeout bounds one try of a claim, which every signed request waits for.
	nonceStoreRequestTimeout = 500 * time.Millisecond
	// nonceTTL is how long a used nonce is remembered, the signature's replay window.
	nonceTTL = 5 * time.Minute
)

// setupServiceAuthNonceStore returns where the API remembers the nonces of signed service
// requests, so that each request is good for one use.
//
// Env:
//
//	LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_ADDR      host:port of the Redis or Valkey the
//	                                                replicas share. Empty: each replica
//	                                                remembers alone, which protects one
//	                                                replica only.
//	LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_PASSWORD  the AUTH token, empty for none.
//	LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_CA_FILE   PEM of the authority the server's
//	                                                certificate chains to; empty means the
//	                                                system roots.
//
// The connection is always TLS with the certificate verified, and no setting turns that
// off: whoever can answer in the store's place can make a used nonce look new (#579).
//
// A configured store that does not answer fails the boot, the same class as a missing
// database URL. One that stops answering later makes the authenticator refuse signed
// requests until it is back.
func setupServiceAuthNonceStore(logger *slog.Logger) (serviceauth.NonceStore, error) {
	addr := strings.TrimSpace(os.Getenv("LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_ADDR"))
	if addr == "" {
		logger.Info("service-auth nonce store: in-memory, for one replica only (set LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_ADDR to share it)")
		return serviceauth.NewInMemoryNonceStore(nonceTTL), nil
	}
	tlsConfig, err := sharedStoreTLS(addr, "LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_CA_FILE")
	if err != nil {
		return nil, fmt.Errorf("service-auth nonce store: %w", err)
	}
	options := &redis.Options{
		Addr:      addr,
		Password:  os.Getenv("LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_PASSWORD"),
		TLSConfig: tlsConfig,
		// A closed TLS connection is noticed only when it is used, and a failover closes them
		// all. The pool keeps fewer idle connections than there are retries, so a claim runs
		// out of closed ones and dials. Sending it again is safe: the store records which call
		// made it (contracts, RedisNonceStore.Claim).
		MaxRetries:      nonceStoreRetries,
		MaxIdleConns:    nonceStoreIdleConns,
		DialerRetries:   1,
		ConnMaxIdleTime: sharedStoreMaxIdleTime,
		DialTimeout:     nonceStoreRequestTimeout,
		ReadTimeout:     nonceStoreRequestTimeout,
		WriteTimeout:    nonceStoreRequestTimeout,
	}
	client := redis.NewClient(options)
	client.AddHook(freshConnectionFallback{options: *options})

	ctx, cancel := context.WithTimeout(context.Background(), nonceStoreBootstrapTimeout)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		if cerr := client.Close(); cerr != nil {
			logger.Warn("service-auth nonce store: closing the unreachable client failed", "error", cerr)
		}
		return nil, fmt.Errorf("service-auth nonce store: LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_ADDR=%s is set but the store did not answer over TLS within %s: %w",
			addr, nonceStoreBootstrapTimeout, err)
	}

	logger.Info("service-auth nonce store: shared", "addr", addr)
	return serviceauth.NewRedisNonceStore(client, nonceTTL), nil
}

// freshConnectionFallback sends a command once more over a connection of its own when every
// connection the pool gave it was lost.
//
// The pool's retries do not reach a fresh connection when it holds more dead connections than
// retries, and go-redis v9.19 lets it hold more idle connections than MaxIdleConns: Put checks
// the count before it takes the lock that appends, so connections returned together all pass
// the check, and a dial whose caller gave up joins the idle list with no check at all
// (internal/pool/pool.go, putConn and putIdleConn). After a burst, a failover can leave more
// lost connections than any retry count assumes. A client of its own has no pooled connection, so its one try dials. Sending
// the same command again is safe, as for the pool's retries: the store records which call
// made the claim (contracts, RedisNonceStore.Claim).
//
// The client lives for one try and is closed after it, rather than kept with MaxIdleConns 0:
// a kept client is a second pool, and a failover would leave it the same dead connections.
type freshConnectionFallback struct{ options redis.Options }

// newFallbackClient builds the client of the one try; tests watch it.
var newFallbackClient = redis.NewClient

func (freshConnectionFallback) DialHook(next redis.DialHook) redis.DialHook { return next }

func (freshConnectionFallback) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (h freshConnectionFallback) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if err == nil || ctx.Err() != nil || !lostConnection(err) || !claimCommands[cmd.Name()] {
			return err
		}
		options := h.options
		options.PoolSize, options.MaxIdleConns, options.MaxRetries = 1, 1, -1
		fresh := newFallbackClient(&options)
		defer func() { _ = fresh.Close() }()
		cmd.SetErr(nil)
		return fresh.Process(ctx, cmd)
	}
}

// claimCommands are the commands a claim sends (contracts, RedisNonceStore.Claim). The hook
// also sees the ones go-redis sends to set up each connection it dials (HELLO, CLIENT), which
// fail with that connection; sending those again would build a client per dial, not per claim.
var claimCommands = map[string]bool{"set": true, "get": true}

// lostConnection reports an error of the connection rather than an answer of the store.
func lostConnection(err error) bool {
	var answer redis.Error
	if errors.As(err, &answer) {
		return false
	}
	var netErr net.Error
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.As(err, &netErr)
}
