// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package edgeresolver answers the edge's question "which cell serves this host?" from the
// routes store the API publishes (route:<host> = {"cellId": ...}), so the edge keeps routing
// custom domains and issuing their certificates while the API is down.
//
// The API publishes a custom domain only once it is active, and the edge obtains the
// certificate after that, so a domain still provisioning is refused here as it is by the
// API. The resolver serves a copy of the store it read last (the last good index), refreshed
// every Interval. While the store cannot be read the copy keeps serving for at most MaxAge;
// past that every host is refused, because a copy that old may still hold a domain its
// customer removed. During such an outage no new domain propagates either, so another
// tenant cannot claim a removed host from a stale copy.
package edgeresolver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	// CellHeader carries the cell that serves the host, as the API's /internal/edge/route does.
	CellHeader = "X-Loop-Runtime-Cell"
	// IndexAgeMetric is the time since the last good read of the store.
	IndexAgeMetric = "loop_edge_resolver_index_age_seconds"
	// DefaultInterval is how often the store is read.
	DefaultInterval = 30 * time.Second
	// DefaultMaxAge is how long the last good index serves while the store cannot be read.
	DefaultMaxAge = time.Hour

	routeKeyPrefix = "route:"
)

// Store is the routes store: every key with its raw value.
type Store interface {
	Entries(ctx context.Context) (map[string]string, error)
}

// Config configures a Resolver. Store and Registerer are required.
type Config struct {
	Store      Store
	MaxAge     time.Duration // DefaultMaxAge when zero
	Now        func() time.Time
	Registerer prometheus.Registerer
}

// Resolver serves the last good index of the routes store.
type Resolver struct {
	store  Store
	maxAge time.Duration
	now    func() time.Time

	mu     sync.RWMutex
	cells  map[string]string // host → cell
	readAt time.Time         // zero until the first good read

	ageGauge prometheus.GaugeFunc
}

// New builds a Resolver and registers its index age metric.
func New(cfg Config) (*Resolver, error) {
	if cfg.Store == nil {
		return nil, errors.New("edge resolver: a routes store is required")
	}
	if cfg.Registerer == nil {
		return nil, errors.New("edge resolver: a metrics registerer is required")
	}
	if cfg.MaxAge < 0 {
		return nil, fmt.Errorf("edge resolver: maximum index age %s is negative", cfg.MaxAge)
	}
	r := &Resolver{store: cfg.Store, maxAge: cfg.MaxAge, now: cfg.Now}
	if r.maxAge == 0 {
		r.maxAge = DefaultMaxAge
	}
	if r.now == nil {
		r.now = time.Now
	}
	r.ageGauge = prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: IndexAgeMetric,
		Help: "Seconds since the edge resolver last read the routes store. Past the maximum age the resolver refuses every host.",
	}, r.indexAgeSeconds)
	if err := cfg.Registerer.Register(r.ageGauge); err != nil {
		return nil, fmt.Errorf("edge resolver: register %s: %w", IndexAgeMetric, err)
	}
	return r, nil
}

// indexAgeSeconds is the age of the index, or -1 before the first good read.
func (r *Resolver) indexAgeSeconds() float64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.readAt.IsZero() {
		return -1
	}
	return r.now().Sub(r.readAt).Seconds()
}

// Refresh reads the store and replaces the index. On any error the last good index stays.
func (r *Resolver) Refresh(ctx context.Context) error {
	entries, err := r.store.Entries(ctx)
	if err != nil {
		return fmt.Errorf("edge resolver: read the routes store: %w", err)
	}
	cells := make(map[string]string, len(entries))
	for key, value := range entries {
		host, ok := strings.CutPrefix(key, routeKeyPrefix)
		if !ok {
			continue
		}
		var entry struct {
			CellID string `json:"cellId"`
		}
		if err := json.Unmarshal([]byte(value), &entry); err != nil {
			return fmt.Errorf("edge resolver: read %s: %w", key, err)
		}
		if entry.CellID == "" {
			return fmt.Errorf("edge resolver: %s names no cell", key)
		}
		cells[normalizeHost(host)] = entry.CellID
	}
	r.mu.Lock()
	r.cells, r.readAt = cells, r.now()
	r.mu.Unlock()
	return nil
}

// Run refreshes every interval until ctx ends. A failed read is reported to onError and
// the last good index keeps serving.
func (r *Resolver) Run(ctx context.Context, interval time.Duration, onError func(error)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := r.Refresh(ctx); err != nil && ctx.Err() == nil {
			onError(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// errIndexStale means the last good index is older than the maximum age, or there is none.
var errIndexStale = errors.New("no routes index younger than the maximum age")

// lookup returns the cell that serves host, "" when the index does not hold it.
func (r *Resolver) lookup(host string) (string, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.readAt.IsZero() || r.now().Sub(r.readAt) > r.maxAge {
		return "", errIndexStale
	}
	return r.cells[normalizeHost(host)], nil
}

// Handler answers /ask?domain=<host> (Caddy's on-demand TLS question) and, without the
// query, the X-Forwarded-Host of a forward_auth subrequest: 200 with CellHeader for a host
// the index holds, 404 for one it does not, 503 when the index is too old to trust.
func (r *Resolver) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/ask", func(w http.ResponseWriter, req *http.Request) {
		host := req.URL.Query().Get("domain")
		if host == "" {
			host = req.Header.Get("X-Forwarded-Host")
		}
		if host == "" {
			http.Error(w, "missing host: send ?domain= or X-Forwarded-Host", http.StatusBadRequest)
			return
		}
		cell, err := r.lookup(host)
		switch {
		case err != nil:
			http.Error(w, "This service is temporarily unavailable. Try again shortly.", http.StatusServiceUnavailable)
		case cell == "":
			http.Error(w, "No service is deployed at this address.", http.StatusNotFound)
		default:
			w.Header().Set(CellHeader, cell)
			w.WriteHeader(http.StatusOK)
		}
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		if _, err := r.lookup(""); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}

// normalizeHost lowercases a host and drops a trailing dot and any port.
func normalizeHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if i := strings.LastIndexByte(host, ':'); i >= 0 && !strings.Contains(host[i:], "]") {
		host = host[:i]
	}
	return strings.TrimSuffix(host, ".")
}
