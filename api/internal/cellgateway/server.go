// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// Outbox is what the gateway asks of the delivery outbox for a cell. Every call names the
// cell the request was authenticated as, never one the request names.
type Outbox interface {
	Claim(ctx context.Context, cellID string, lease time.Duration, batch int32) ([]ports.ClaimedDeliveryCommand, error)
	Acknowledge(ctx context.Context, ack ports.DeliveryAck) error
	Defer(ctx context.Context, claim ports.DeliveryClaim, retryAfter time.Duration, reason string) error
	Fail(ctx context.Context, claim ports.DeliveryClaim, reason string) error
	ReportStatus(ctx context.Context, status ports.DeliveryStatus) (changed bool, err error)
	StatusVersions(ctx context.Context, cellID string, environmentUIDs []string) ([]int64, error)
	ObserveCell(ctx context.Context, report ports.CellReport) (ports.CellReportOutcome, error)
}

// CellRegistry answers whether a cell is registered and in which status.
type CellRegistry interface {
	// CellStatus is the cell's status in the cells table; ErrCellNotServed when the cell
	// is not registered.
	CellStatus(ctx context.Context, cellID string) (string, error)
}

// servedStatuses are the cell statuses the gateway serves. A cell in maintenance takes no
// new placement, but the environments already in it still need rollbacks and deletions.
// A status not listed here, including one added to the cells table later, is refused.
var servedStatuses = map[string]bool{"active": true, "draining": true, "maintenance": true}

// Serves reports whether the gateway serves a cell in this status.
func Serves(status string) bool { return servedStatuses[status] }

// Config is what the gateway's handler needs.
type Config struct {
	TrustDomain string
	// ClientCAs is the bundle of CAs that issue cell certificates, as it is now; each
	// request's certificate is verified against it again.
	ClientCAs func() (*x509.CertPool, error)
	// MaxConnectionAge bounds how long one connection is served: the answer to the first
	// request at or past it closes the connection, so the cell opens a new one with a new
	// handshake. An idle connection closes at the server's idle timeout.
	MaxConnectionAge time.Duration
	// Now is the clock the gateway checks certificates and connection ages with; nil is
	// time.Now.
	Now      func() time.Time
	Registry CellRegistry
	Outbox   Outbox
	// Lease is how long a claim lasts; the agent acknowledges or gives a command back
	// within it.
	Lease time.Duration
	// MaxBatch bounds the commands one claim returns.
	MaxBatch int32
	Logger   *slog.Logger
}

func (cfg Config) validate() error {
	switch {
	case cfg.TrustDomain == "":
		return errors.New("cell gateway: no trust domain")
	case cfg.ClientCAs == nil:
		return errors.New("cell gateway: no client CA bundle")
	case cfg.MaxConnectionAge < time.Second:
		return fmt.Errorf("cell gateway: max connection age %s is below one second", cfg.MaxConnectionAge)
	case cfg.Registry == nil || cfg.Outbox == nil:
		return errors.New("cell gateway: no cell registry or outbox")
	case cfg.Lease < time.Second:
		return fmt.Errorf("cell gateway: lease %s is below one second", cfg.Lease)
	case cfg.MaxBatch < 1:
		return fmt.Errorf("cell gateway: max batch %d is below 1", cfg.MaxBatch)
	case cfg.Logger == nil:
		return errors.New("cell gateway: no logger")
	}
	return nil
}

type identityKey struct{}

// IdentityFrom is the cell the request was authenticated as.
func IdentityFrom(ctx context.Context) (CellIdentity, bool) {
	id, ok := ctx.Value(identityKey{}).(CellIdentity)
	return id, ok
}

// NewHandler serves the cell API. Every request is authenticated by its verified client
// certificate and the cell registry before it reaches a route.
func NewHandler(cfg Config) (http.Handler, error) {
	cfg = cfg.withDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc(cellapi.RouteClaim, cfg.claim)
	mux.HandleFunc(cellapi.RouteAcknowledge, cfg.acknowledge)
	mux.HandleFunc(cellapi.RouteDefer, cfg.deferCommand)
	mux.HandleFunc(cellapi.RouteFail, cfg.fail)
	mux.HandleFunc(cellapi.RouteReportStatus, cfg.reportStatus)
	mux.HandleFunc(cellapi.RouteStatusVersions, cfg.statusVersions)
	mux.HandleFunc(cellapi.RouteObserve, cfg.observe)
	return countAnswers(mux, cfg.authenticate(mux)), nil
}

// countAnswers counts each answer of next by the route mux matches, the status sent and
// the cell authenticate verified, so the refusals of authenticate count under the route
// they were for.
func countAnswers(mux *http.ServeMux, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := "unmatched"
		if _, pattern := mux.Handler(r); pattern != "" {
			route = pattern
		}
		cell := &verifiedCell{name: "unverified"}
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r.WithContext(context.WithValue(r.Context(), verifiedCellKey{}, cell)))
		metrics.CellGatewayRequests.WithLabelValues(route, strconv.Itoa(sw.status), cell.name).Inc()
	})
}

type verifiedCellKey struct{}

// verifiedCell is where authenticate leaves the cell a verified certificate names, for
// countAnswers to count the answer under.
type verifiedCell struct{ name string }

// statusWriter keeps the status of the answer: the first WriteHeader, or 200 when the body
// is written without one.
type statusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *statusWriter) WriteHeader(status int) {
	if !w.wroteHeader {
		w.status, w.wroteHeader = status, true
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	w.wroteHeader = true
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (cfg Config) withDefaults() Config {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return cfg
}

type connOpenedKey struct{}

// ConnContext records when the connection opened, for MaxConnectionAge; NewServer sets
// it on the server.
func (cfg Config) ConnContext(ctx context.Context, _ net.Conn) context.Context {
	return context.WithValue(ctx, connOpenedKey{}, cfg.withDefaults().Now())
}

// authenticate admits a request only from a cell whose certificate is valid now, against
// the bundle as it is now, and whose status the gateway serves. The handshake checked the
// certificate when the connection opened; the connection can outlive the certificate, its
// CA's place in the bundle and the cell's status.
func (cfg Config) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		now := cfg.Now()
		// A connection with no record of its opening counts as opened at the zero time,
		// so it is closed after this answer.
		opened, _ := r.Context().Value(connOpenedKey{}).(time.Time)
		if now.Sub(opened) >= cfg.MaxConnectionAge {
			w.Header().Set("Connection", "close")
		}
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			cfg.writeError(w, http.StatusUnauthorized, cellapi.CodeUnauthenticated, "a verified client certificate is required")
			return
		}
		roots, err := cfg.ClientCAs()
		if err != nil {
			cfg.Logger.Error("cell gateway: read the client CA bundle", "error", err)
			cfg.writeError(w, http.StatusServiceUnavailable, cellapi.CodeUnavailable, "the client CA bundle is unavailable")
			return
		}
		if err := verifyCellCertificate(r.TLS.PeerCertificates, roots, now); err != nil {
			cfg.writeError(w, http.StatusUnauthorized, cellapi.CodeUnauthenticated, err.Error())
			return
		}
		id, err := CellIdentityOf(r.TLS.PeerCertificates[0], cfg.TrustDomain)
		if err != nil {
			cfg.writeError(w, http.StatusUnauthorized, cellapi.CodeUnauthenticated, err.Error())
			return
		}
		if cell, ok := r.Context().Value(verifiedCellKey{}).(*verifiedCell); ok {
			cell.name = id.CellID
		}
		status, err := cfg.Registry.CellStatus(r.Context(), id.CellID)
		switch {
		case errors.Is(err, ErrCellNotServed):
			cfg.writeError(w, http.StatusForbidden, cellapi.CodeForbidden, fmt.Sprintf("cell %s is not registered", id.CellID))
			return
		case err != nil:
			cfg.Logger.Error("cell gateway: read the cell registry", "cell_id", id.CellID, "error", err)
			cfg.writeError(w, http.StatusServiceUnavailable, cellapi.CodeUnavailable, "the cell registry is unavailable")
			return
		case !servedStatuses[status]:
			cfg.writeError(w, http.StatusForbidden, cellapi.CodeForbidden, fmt.Sprintf("cell %s is %q, which the gateway does not serve", id.CellID, status))
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, id)))
	})
}

// claim hands the authenticated cell its due commands under a new claim. The cell comes
// from the certificate only; the body says how many commands, and nothing else.
func (cfg Config) claim(w http.ResponseWriter, r *http.Request) {
	id, _ := IdentityFrom(r.Context())
	var req cellapi.ClaimRequest
	if !cfg.decode(w, r, "claim request", &req) {
		return
	}
	if req.Batch < 1 || req.Batch > cfg.MaxBatch {
		cfg.writeError(w, http.StatusBadRequest, cellapi.CodeInvalidRequest, fmt.Sprintf("batch %d is outside 1 to %d", req.Batch, cfg.MaxBatch))
		return
	}
	got, err := cfg.Outbox.Claim(r.Context(), id.CellID, cfg.Lease, req.Batch)
	if err != nil {
		cfg.Logger.Error("cell gateway: claim", "cell_id", id.CellID, "error", err)
		cfg.writeError(w, http.StatusServiceUnavailable, cellapi.CodeUnavailable, "the outbox is unavailable")
		return
	}
	out := cellapi.ClaimResponse{Commands: make([]cellapi.Command, 0, len(got))}
	for _, c := range got {
		out.Commands = append(out.Commands, cellapi.Command{
			ID: c.ID, ClaimID: c.ClaimID, ClaimExpiresAt: c.ClaimExpiresAt, TenantID: c.TenantID,
			EnvironmentUID: c.EnvironmentUID, PlacementEpoch: c.PlacementEpoch, Revision: c.Revision,
			Kind: string(c.Kind), OperationID: c.OperationID, OperationKind: string(c.OperationKind),
			SnapshotDigest: c.SnapshotDigest, Snapshot: c.Snapshot,
		})
	}
	cfg.writeJSON(w, http.StatusOK, out)
}

// decode reads the body as exactly one JSON object of v's fields, at most
// cellapi.MaxRequestBytesOf the request's path, or answers 400 and returns false.
func (cfg Config) decode(w http.ResponseWriter, r *http.Request, what string, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, int64(cellapi.MaxRequestBytesOf(r.URL.Path))))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		cfg.writeError(w, http.StatusBadRequest, cellapi.CodeInvalidRequest, "the body is not a "+what+": "+err.Error())
		return false
	}
	switch err := dec.Decode(&struct{}{}); {
	case err == nil:
		cfg.writeError(w, http.StatusBadRequest, cellapi.CodeInvalidRequest, "the body holds more than one "+what)
		return false
	case !errors.Is(err, io.EOF):
		cfg.writeError(w, http.StatusBadRequest, cellapi.CodeInvalidRequest, "the body does not end after the "+what+": "+err.Error())
		return false
	}
	return true
}

func (cfg Config) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		// The status is sent; the cell sees a truncated body and asks again.
		cfg.Logger.Warn("cell gateway: write the response", "status", status, "error", err)
	}
}

func (cfg Config) writeError(w http.ResponseWriter, status int, code, message string) {
	cfg.writeJSON(w, status, cellapi.ErrorResponse{Code: code, Error: message})
}
