// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// Outbox is what the gateway asks of the delivery outbox for a cell. Every call names the
// cell the request was authenticated as, never one the request names.
type Outbox interface {
	Claim(ctx context.Context, cellID string, lease time.Duration, batch int32) ([]ports.ClaimedDeliveryCommand, error)
	Acknowledge(ctx context.Context, ack ports.DeliveryAck) error
	Defer(ctx context.Context, claim ports.DeliveryClaim, retryAfter time.Duration, reason string) error
	Fail(ctx context.Context, claim ports.DeliveryClaim, reason string) error
	ReportStatus(ctx context.Context, status ports.DeliveryStatus) error
}

// MaxRetryAfter bounds how long a cell may give a command back for.
const MaxRetryAfter = time.Hour

// maxReasonBytes bounds the reason a cell gives for deferring or failing a command.
const maxReasonBytes = 1024

// CellRegistry answers whether a cell is registered and in which status.
type CellRegistry interface {
	// CellStatus is the cell's status in the cells table; ErrCellNotServed when the cell
	// is not registered.
	CellStatus(ctx context.Context, cellID string) (string, error)
}

// Config is what the gateway's handler needs.
type Config struct {
	TrustDomain string
	Registry    CellRegistry
	Outbox      Outbox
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
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/cell/commands/claim", cfg.claim)
	mux.HandleFunc("POST /v1/cell/commands/{id}/acknowledge", cfg.acknowledge)
	mux.HandleFunc("POST /v1/cell/commands/{id}/defer", cfg.deferCommand)
	mux.HandleFunc("POST /v1/cell/commands/{id}/fail", cfg.fail)
	mux.HandleFunc("POST /v1/cell/statuses", cfg.reportStatus)
	return cfg.authenticate(mux), nil
}

func (cfg Config) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
			cfg.writeError(w, http.StatusUnauthorized, codeUnauthenticated, "a verified client certificate is required")
			return
		}
		id, err := CellIdentityOf(r.TLS.VerifiedChains[0][0], cfg.TrustDomain)
		if err != nil {
			cfg.writeError(w, http.StatusUnauthorized, codeUnauthenticated, err.Error())
			return
		}
		status, err := cfg.Registry.CellStatus(r.Context(), id.CellID)
		switch {
		case errors.Is(err, ErrCellNotServed):
			cfg.writeError(w, http.StatusForbidden, codeForbidden, fmt.Sprintf("cell %s is not registered", id.CellID))
			return
		case err != nil:
			cfg.Logger.Error("cell gateway: read the cell registry", "cell_id", id.CellID, "error", err)
			cfg.writeError(w, http.StatusServiceUnavailable, codeUnavailable, "the cell registry is unavailable")
			return
		case status == "retired":
			cfg.writeError(w, http.StatusForbidden, codeForbidden, fmt.Sprintf("cell %s is retired", id.CellID))
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, id)))
	})
}

type claimRequest struct {
	Batch int32 `json:"batch"`
}

type claimedCommand struct {
	ID             string    `json:"id"`
	ClaimID        string    `json:"claim_id"`
	ClaimExpiresAt time.Time `json:"claim_expires_at"`
	TenantID       string    `json:"tenant_id"`
	EnvironmentUID string    `json:"environment_uid"`
	PlacementEpoch int64     `json:"placement_epoch"`
	Revision       int64     `json:"revision"`
	Kind           string    `json:"kind"`
	OperationID    string    `json:"operation_id"`
	OperationKind  string    `json:"operation_kind"`
	SnapshotDigest string    `json:"snapshot_digest"`
	Snapshot       []byte    `json:"snapshot"`
}

type claimResponse struct {
	Commands []claimedCommand `json:"commands"`
}

// claim hands the authenticated cell its due commands under a new claim. The cell comes
// from the certificate only; the body says how many commands, and nothing else.
func (cfg Config) claim(w http.ResponseWriter, r *http.Request) {
	id, _ := IdentityFrom(r.Context())
	var req claimRequest
	if !cfg.decode(w, r, "claim request", &req) {
		return
	}
	if req.Batch < 1 || req.Batch > cfg.MaxBatch {
		cfg.writeError(w, http.StatusBadRequest, codeInvalidRequest, fmt.Sprintf("batch %d is outside 1 to %d", req.Batch, cfg.MaxBatch))
		return
	}
	got, err := cfg.Outbox.Claim(r.Context(), id.CellID, cfg.Lease, req.Batch)
	if err != nil {
		cfg.Logger.Error("cell gateway: claim", "cell_id", id.CellID, "error", err)
		cfg.writeError(w, http.StatusServiceUnavailable, codeUnavailable, "the outbox is unavailable")
		return
	}
	out := claimResponse{Commands: make([]claimedCommand, 0, len(got))}
	for _, c := range got {
		out.Commands = append(out.Commands, claimedCommand{
			ID: c.ID, ClaimID: c.ClaimID, ClaimExpiresAt: c.ClaimExpiresAt, TenantID: c.TenantID,
			EnvironmentUID: c.EnvironmentUID, PlacementEpoch: c.PlacementEpoch, Revision: c.Revision,
			Kind: string(c.Kind), OperationID: c.OperationID, OperationKind: string(c.OperationKind),
			SnapshotDigest: c.SnapshotDigest, Snapshot: c.Snapshot,
		})
	}
	cfg.writeJSON(w, http.StatusOK, out)
}

// decode reads the body as exactly one JSON object of v's fields, at most maxBodyBytes, or
// answers 400 and returns false.
func (cfg Config) decode(w http.ResponseWriter, r *http.Request, what string, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		cfg.writeError(w, http.StatusBadRequest, codeInvalidRequest, "the body is not a "+what+": "+err.Error())
		return false
	}
	switch err := dec.Decode(&struct{}{}); {
	case err == nil:
		cfg.writeError(w, http.StatusBadRequest, codeInvalidRequest, "the body holds more than one "+what)
		return false
	case !errors.Is(err, io.EOF):
		cfg.writeError(w, http.StatusBadRequest, codeInvalidRequest, "the body does not end after the "+what+": "+err.Error())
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

// errorResponse is every refusal: code is what the agent acts on, error is for people.
type errorResponse struct {
	Code  string `json:"code"`
	Error string `json:"error"`
}

func (cfg Config) writeError(w http.ResponseWriter, status int, code, message string) {
	cfg.writeJSON(w, status, errorResponse{Code: code, Error: message})
}
