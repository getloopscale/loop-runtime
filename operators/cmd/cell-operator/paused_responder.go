// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/getloopscale/loop-runtime/operators/internal/pausedpage"
)

// pausedDrain bounds the wait for the requests in flight once the responder is told to stop.
const pausedDrain = 10 * time.Second

// runPausedResponder serves the paused page until ctx ends. It is ready once its port listens
// and stops being ready before it drains, so the routers stop sending to it first.
func runPausedResponder(ctx context.Context, cfg config) error {
	log := ctrl.Log.WithName("paused-responder")
	ln, err := net.Listen("tcp", cfg.pausedAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.pausedAddr, err)
	}
	var ready atomic.Bool
	health := http.NewServeMux()
	health.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	health.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			http.Error(w, "the paused responder is not serving", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	servers := []*http.Server{
		{Handler: pausedpage.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10},
		{Addr: cfg.healthProbeAddr, Handler: health, ReadHeaderTimeout: 10 * time.Second},
	}
	errs := make(chan error, 2)
	go func() { errs <- servers[0].Serve(ln) }()
	go func() { errs <- servers[1].ListenAndServe() }()
	ready.Store(true)
	log.Info("serving the paused page", "address", cfg.pausedAddr)
	var stop error
	select {
	case <-ctx.Done():
	case stop = <-errs:
		if errors.Is(stop, http.ErrServerClosed) {
			stop = nil
		}
	}
	ready.Store(false)
	shutdown, cancel := context.WithTimeout(context.Background(), pausedDrain)
	defer cancel()
	for _, s := range servers {
		if err := s.Shutdown(shutdown); err != nil && stop == nil {
			stop = fmt.Errorf("shut the server down: %w", err)
		}
	}
	return stop
}
