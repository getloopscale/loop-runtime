// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Command edge-resolver answers the edge's question "which cell serves this host?" from the
// routes store, so the edge keeps routing custom domains and issuing their certificates
// while the API is down (package edgeresolver). It runs beside every Caddy that serves
// custom domains: a systemd unit on the staging host (infra/staging/systemd) and a sidecar
// of the loop-edge fleet (charts/loop-edge).
//
// Configuration, from the environment:
//
//	EDGE_RESOLVER_KVS_ARN         the CloudFront KeyValueStore the API publishes the routes to
//	EDGE_RESOLVER_LISTEN          the address of /ask and /healthz (127.0.0.1:9181)
//	EDGE_RESOLVER_METRICS_LISTEN  the address of /metrics and /healthz (127.0.0.1:9182)
//	EDGE_RESOLVER_INTERVAL        how often the store is read (30s)
//	EDGE_RESOLVER_MAX_AGE         how long the last good read serves while the store fails (1h)
//
// The store is reached with the default AWS configuration: AWS_REGION, the credentials, and
// AWS_ENDPOINT_URL and AWS_CA_BUNDLE on staging, where the AWS emulator serves it.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/getloopscale/loop-runtime/api/internal/builds/cloudfrontkvs"
	"github.com/getloopscale/loop-runtime/api/internal/edgeresolver"
)

type config struct {
	kvsARN        string
	listen        string
	metricsListen string
	interval      time.Duration
	maxAge        time.Duration
}

func loadConfig(getenv func(string) string) (config, error) {
	cfg := config{
		kvsARN:        getenv("EDGE_RESOLVER_KVS_ARN"),
		listen:        orDefault(getenv("EDGE_RESOLVER_LISTEN"), "127.0.0.1:9181"),
		metricsListen: orDefault(getenv("EDGE_RESOLVER_METRICS_LISTEN"), "127.0.0.1:9182"),
		interval:      edgeresolver.DefaultInterval,
		maxAge:        edgeresolver.DefaultMaxAge,
	}
	if cfg.kvsARN == "" {
		return config{}, errors.New("EDGE_RESOLVER_KVS_ARN is not set: name the key value store the API publishes the routes to")
	}
	for name, d := range map[string]*time.Duration{"EDGE_RESOLVER_INTERVAL": &cfg.interval, "EDGE_RESOLVER_MAX_AGE": &cfg.maxAge} {
		raw := getenv(name)
		if raw == "" {
			continue
		}
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			return config{}, fmt.Errorf("%s=%q is not a duration: %w", name, raw, err)
		}
		if parsed <= 0 {
			return config{}, fmt.Errorf("%s=%q must be positive", name, raw)
		}
		*d = parsed
	}
	if cfg.maxAge <= cfg.interval {
		return config{}, fmt.Errorf("EDGE_RESOLVER_MAX_AGE (%s) must be longer than EDGE_RESOLVER_INTERVAL (%s): one late read would refuse every host", cfg.maxAge, cfg.interval)
	}
	return cfg, nil
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// metricsHandler serves /metrics and /healthz on the metrics address, the one a kubelet
// probe and Prometheus reach. /ask is not here: it stays on the loopback address.
func metricsHandler(registry *prometheus.Registry, resolver *edgeresolver.Resolver) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	mux.Handle("/healthz", resolver.Handler())
	return mux
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(logger); err != nil {
		logger.Error("edge resolver stopped", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	store, err := cloudfrontkvs.NewFromEnvironment(ctx, cfg.kvsARN)
	if err != nil {
		return err
	}
	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	resolver, err := edgeresolver.New(edgeresolver.Config{Store: store, MaxAge: cfg.maxAge, Registerer: registry})
	if err != nil {
		return err
	}
	go resolver.Run(ctx, cfg.interval, func(err error) {
		logger.Warn("edge resolver: the routes store could not be read; the last good index keeps serving", "error", err)
	})

	servers := []*http.Server{
		{Addr: cfg.listen, Handler: resolver.Handler(), ReadHeaderTimeout: 5 * time.Second},
		{Addr: cfg.metricsListen, Handler: metricsHandler(registry, resolver), ReadHeaderTimeout: 5 * time.Second},
	}
	errs := make(chan error, len(servers))
	for _, s := range servers {
		go func(s *http.Server) {
			if err := s.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				errs <- fmt.Errorf("serve %s: %w", s.Addr, err)
			}
		}(s)
	}
	logger.Info("edge resolver serving", "listen", cfg.listen, "metrics", cfg.metricsListen,
		"interval", cfg.interval.String(), "max_age", cfg.maxAge.String())

	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(shutdown)
	}
	return err
}
