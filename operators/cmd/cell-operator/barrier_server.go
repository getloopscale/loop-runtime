// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"

	"github.com/getloopscale/loop-runtime/operators/internal/barrierserver"
)

// barrierDrain bounds the wait for the requests in flight once the server is told to stop.
// The pod's grace period covers it after the preStop sleep (templates/cell-barrier.yaml).
const barrierDrain = 15 * time.Second

// runBarrierServer serves the barrier's webhooks over TLS until ctx ends. The key pair is read
// from cfg.tlsDir and read again when its files change, so a renewal by cert-manager needs no
// restart. The pod is ready once the key pair is loaded and the webhook port listens.
func runBarrierServer(ctx context.Context, cfg config, restCfg *rest.Config) error {
	log := ctrl.Log.WithName("barrier-server")
	live, err := barrierserver.NewLiveClient(restCfg)
	if err != nil {
		return err
	}
	handler, err := barrierserver.Handler(barrierserver.Config{
		Operator: cfg.operator, Controllers: cfg.controllers, SystemCreators: cfg.systemCreators,
		ExclusionSystem: cfg.exclusionSystem, Namespace: cfg.platformNamespace, StartupNamespaces: cfg.startupNS,
	}, live)
	if err != nil {
		return err
	}
	watcher, err := certwatcher.New(cfg.tlsCertFile(), cfg.tlsKeyFile())
	if err != nil {
		return fmt.Errorf("load the serving key pair from %s: %w", cfg.tlsDir, err)
	}
	ln, err := net.Listen("tcp", cfg.webhookAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.webhookAddr, err)
	}
	var ready atomic.Bool
	health := http.NewServeMux()
	health.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	health.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			http.Error(w, "the webhook server is not serving yet", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	servers := []*http.Server{
		{Handler: handler, ReadHeaderTimeout: 10 * time.Second, TLSConfig: &tls.Config{GetCertificate: watcher.GetCertificate, MinVersion: tls.VersionTLS12}},
		{Addr: cfg.healthProbeAddr, Handler: health, ReadHeaderTimeout: 10 * time.Second},
	}
	errs := make(chan error, 3)
	go func() { errs <- watcher.Start(ctx) }()
	go func() { errs <- servers[0].ServeTLS(ln, "", "") }()
	go func() { errs <- servers[1].ListenAndServe() }()
	ready.Store(true)
	log.Info("serving the barrier's webhooks", "address", cfg.webhookAddr, "platformNamespace", cfg.platformNamespace)
	var stop error
	select {
	case <-ctx.Done():
	case stop = <-errs:
		if errors.Is(stop, http.ErrServerClosed) {
			stop = nil
		}
	}
	// The API server sends no new request to a pod that is not ready; those in flight finish.
	ready.Store(false)
	shutdown, cancel := context.WithTimeout(context.Background(), barrierDrain)
	defer cancel()
	for _, s := range servers {
		if err := s.Shutdown(shutdown); err != nil && stop == nil {
			stop = fmt.Errorf("shut the server down: %w", err)
		}
	}
	return stop
}
