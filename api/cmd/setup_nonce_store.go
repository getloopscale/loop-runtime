// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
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
	client := redis.NewClient(&redis.Options{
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
	})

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
