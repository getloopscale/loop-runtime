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
	// nonceStoreRequestTimeout bounds one claim, which every signed request waits for.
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
		// No second try: if the store took the nonce and only its answer was lost, a retry
		// would find the nonce used and call the caller's first use a replay.
		MaxRetries:   -1,
		DialTimeout:  nonceStoreRequestTimeout,
		ReadTimeout:  nonceStoreRequestTimeout,
		WriteTimeout: nonceStoreRequestTimeout,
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
