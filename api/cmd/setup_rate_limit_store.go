// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/middleware/slidingwindow"
)

// rateLimitStorePingTimeout bounds the PING at boot, which only tells the log
// whether the store answers.
const rateLimitStorePingTimeout = 2 * time.Second

// setupRateLimitCounters returns where the API's rate limits count (#430).
//
// Env:
//
//	LOOP_RUNTIME_RATE_LIMIT_STORE_ADDR      host:port of the Redis or Valkey the replicas share.
//	                                        Empty: each replica counts in its own memory.
//	LOOP_RUNTIME_RATE_LIMIT_STORE_PASSWORD  the AUTH token, empty for none.
//	LOOP_RUNTIME_RATE_LIMIT_STORE_TLS       "true" (the default) or "false".
//	LOOP_RUNTIME_RATE_LIMIT_STORE_CA_FILE   PEM of the authority the server's certificate
//	                                        chains to; empty means the system roots.
//
// A malformed setting fails the boot. A store that does not answer does not:
// unlike the replay-protection nonce store, a rate limit has a safe degraded
// mode, the per-replica count every request falls back to while the store is
// down. The boot PING only logs, and the client reconnects by itself.
func setupRateLimitCounters(logger *slog.Logger) (slidingwindow.Factory, error) {
	addr := strings.TrimSpace(os.Getenv("LOOP_RUNTIME_RATE_LIMIT_STORE_ADDR"))
	if addr == "" {
		logger.Info("rate limits: counted per replica (set LOOP_RUNTIME_RATE_LIMIT_STORE_ADDR to share them)")
		return nil, nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("LOOP_RUNTIME_RATE_LIMIT_STORE_ADDR=%q is not host:port: %w", addr, err)
	}

	opts := &redis.Options{
		Addr:     addr,
		Password: os.Getenv("LOOP_RUNTIME_RATE_LIMIT_STORE_PASSWORD"),
		// One try per decision: a retry would spend the request's time budget
		// on a store that just failed, and the fallback is already safe.
		MaxRetries:   -1,
		DialTimeout:  time.Second,
		ReadTimeout:  slidingwindow.DefaultStoreTimeout,
		WriteTimeout: slidingwindow.DefaultStoreTimeout,
	}
	switch v := strings.TrimSpace(os.Getenv("LOOP_RUNTIME_RATE_LIMIT_STORE_TLS")); v {
	case "", "true":
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
		if caFile := os.Getenv("LOOP_RUNTIME_RATE_LIMIT_STORE_CA_FILE"); caFile != "" {
			// The path is the operator's: the mount of a ConfigMap the chart names.
			pem, err := os.ReadFile(caFile) // #nosec G304
			if err != nil {
				return nil, fmt.Errorf("LOOP_RUNTIME_RATE_LIMIT_STORE_CA_FILE: %w", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("LOOP_RUNTIME_RATE_LIMIT_STORE_CA_FILE=%s holds no PEM certificate", caFile)
			}
			tlsConfig.RootCAs = pool
		}
		opts.TLSConfig = tlsConfig
	case "false":
	default:
		return nil, fmt.Errorf("LOOP_RUNTIME_RATE_LIMIT_STORE_TLS must be \"true\" or \"false\", got %q", v)
	}
	client := redis.NewClient(opts)

	ctx, cancel := context.WithTimeout(context.Background(), rateLimitStorePingTimeout)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		logger.Warn("rate limits: the shared store did not answer at boot; each replica counts alone until it does",
			"addr", addr, "error", err)
	} else {
		logger.Info("rate limits: shared store", "addr", addr, "tls", opts.TLSConfig != nil)
	}

	// One log line per counter per minute at most: a store outage fails every
	// request, and the metric carries the count.
	logThrottle := slidingwindow.New(1, time.Minute, nil)
	store := slidingwindow.NewStore(client, slidingwindow.StoreOptions{
		OnError: func(name string, err error) {
			metrics.RateLimitStoreErrorsTotal.WithLabelValues(name).Inc()
			if ok, _ := logThrottle.Allow(name); ok {
				logger.Warn("rate limits: the shared store failed; this replica counts alone for now",
					"counter", name, "error", err)
			}
		},
	})
	return store.Counter, nil
}
