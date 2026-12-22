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

// Outbox is what the gateway asks of the delivery outbox for a cell.
type Outbox interface {
	Claim(ctx context.Context, cellID string, lease time.Duration, batch int32) ([]ports.ClaimedDeliveryCommand, error)
}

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
	return cfg.authenticate(mux), nil
}

func (cfg Config) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
			cfg.writeError(w, http.StatusUnauthorized, "a verified client certificate is required")
			return
		}
		id, err := CellIdentityOf(r.TLS.VerifiedChains[0][0], cfg.TrustDomain)
		if err != nil {
			cfg.writeError(w, http.StatusUnauthorized, err.Error())
			return
		}
		status, err := cfg.Registry.CellStatus(r.Context(), id.CellID)
		switch {
		case errors.Is(err, ErrCellNotServed):
			cfg.writeError(w, http.StatusForbidden, fmt.Sprintf("cell %s is not registered", id.CellID))
			return
		case err != nil:
			cfg.Logger.Error("cell gateway: read the cell registry", "cell_id", id.CellID, "error", err)
			cfg.writeError(w, http.StatusServiceUnavailable, "the cell registry is unavailable")
			return
		case status == "retired":
			cfg.writeError(w, http.StatusForbidden, fmt.Sprintf("cell %s is retired", id.CellID))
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
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		cfg.writeError(w, http.StatusBadRequest, "the body is not a claim request: "+err.Error())
		return
	}
	switch err := dec.Decode(&struct{}{}); {
	case err == nil:
		cfg.writeError(w, http.StatusBadRequest, "the body holds more than one claim request")
		return
	case !errors.Is(err, io.EOF):
		cfg.writeError(w, http.StatusBadRequest, "the body does not end after the claim request: "+err.Error())
		return
	}
	if req.Batch < 1 || req.Batch > cfg.MaxBatch {
		cfg.writeError(w, http.StatusBadRequest, fmt.Sprintf("batch %d is outside 1 to %d", req.Batch, cfg.MaxBatch))
		return
	}
	got, err := cfg.Outbox.Claim(r.Context(), id.CellID, cfg.Lease, req.Batch)
	if err != nil {
		cfg.Logger.Error("cell gateway: claim", "cell_id", id.CellID, "error", err)
		cfg.writeError(w, http.StatusServiceUnavailable, "the outbox is unavailable")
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

func (cfg Config) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		// The status is sent; the cell sees a truncated body and asks again.
		cfg.Logger.Warn("cell gateway: write the response", "status", status, "error", err)
	}
}

func (cfg Config) writeError(w http.ResponseWriter, status int, message string) {
	cfg.writeJSON(w, status, map[string]string{"error": message})
}
