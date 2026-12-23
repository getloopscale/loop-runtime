// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// Start loads the credentials, listens on addr and serves the cell API over mutual TLS
// until ctx ends. It returns once it listens, with the address it bound and a channel
// that carries the error the server stopped on, if it stops before ctx ends.
func Start(ctx context.Context, addr string, creds *FileCredentials, cfg Config) (net.Addr, <-chan error, error) {
	if err := creds.Load(); err != nil {
		return nil, nil, err
	}
	cfg.ClientCAs = creds.ClientCAs
	srv, err := NewServer(cfg)
	if err != nil {
		return nil, nil, err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("cell gateway: listen on %s: %w", addr, err)
	}
	stopped := make(chan error, 1)
	go func() {
		err := srv.Serve(tls.NewListener(ln, creds.TLSConfig()))
		if !errors.Is(err, http.ErrServerClosed) {
			stopped <- fmt.Errorf("cell gateway: serve: %w", err)
		}
		close(stopped)
	}()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdown); err != nil {
			cfg.Logger.Error("cell gateway: shutdown", "error", err)
		}
	}()
	return ln.Addr(), stopped, nil
}

// NewServer is the gateway's HTTP server, without its listener: the handler, the
// timeouts, and the record of when each connection opened.
func NewServer(cfg Config) (*http.Server, error) {
	handler, err := NewHandler(cfg)
	if err != nil {
		return nil, err
	}
	return &http.Server{
		Handler:           handler,
		ConnContext:       cfg.ConnContext,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		// Refused handshakes are what an attack on the gateway looks like: log them.
		ErrorLog: slog.NewLogLogger(cfg.Logger.Handler(), slog.LevelWarn),
	}, nil
}
