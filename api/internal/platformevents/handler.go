// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package platformevents records the events platform services post for a tenant, so the
// console delivers them to the tenant's webhooks from the same outbox as the API's deploy
// events (platform_events, getloopscale/loop-databases#18). A service is authenticated by its
// workload identity (workloadauth.Require) and may post only the event types configured for
// its service account.
package platformevents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/httpio"
	"github.com/getloopscale/loop-runtime/api/internal/workloadauth"
)

// Route is where a platform service posts an event.
const Route = "/internal/v1/events"

// MaxEventBytes is the largest request the route reads. A decision, not a measured need: the
// largest event the platform emits today, deploy.failed with a 63 character project and
// environment and a commit, is 313 bytes, and 16 KiB leaves fifty times that for the events
// services add while keeping one bad caller from filling the outbox with megabytes a row.
const MaxEventBytes = 16 << 10

// maxKeyLength matches platform_events_idempotency_key_check (migration 000083).
const maxKeyLength = 200

// idempotencyKey keeps a key printable and free of spaces, so it reads the same in a log line
// and in the X-LoopScale-Delivery the console derives from it.
var idempotencyKey = regexp.MustCompile(`^[A-Za-z0-9._:/@+-]+$`)

// Sources maps a service account (system:serviceaccount:<namespace>:<name>) to the event
// types it may post.
type Sources map[string][]string

// Store appends an event and answers whether it is new.
type Store interface {
	Append(ctx context.Context, ev store.PlatformEvent) (bool, error)
}

// Handler serves Route.
type Handler struct {
	store   Store
	sources Sources
	logger  *slog.Logger
}

// NewHandler builds the handler. It is mounted behind workloadauth.Require, which admits only
// the accounts in sources.
func NewHandler(s Store, sources Sources, logger *slog.Logger) *Handler {
	return &Handler{store: s, sources: sources, logger: logger}
}

type request struct {
	IdempotencyKey string          `json:"idempotency_key"`
	EventType      string          `json:"event_type"`
	TenantID       string          `json:"tenant_id"`
	CorrelationID  string          `json:"correlation_id"`
	Payload        json.RawMessage `json:"payload"`
}

// ServeHTTP records the event: 201 when new, 200 when the same source already posted the same
// key. A service that got no answer posts the same event again and records it once.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	caller, ok := workloadauth.FromContext(r.Context())
	if !ok {
		h.logger.Error("platform events: reached without a workload identity; the route must be mounted behind workloadauth.Require")
		httpio.WriteErrorJSON(w, http.StatusInternalServerError, "internal_error", "the caller's identity is unknown")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxEventBytes))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		httpio.WriteErrorJSON(w, http.StatusRequestEntityTooLarge, "event_too_large", "an event is at most 16 KiB")
		return
	}
	if err != nil {
		httpio.WriteErrorJSON(w, http.StatusBadRequest, "invalid_body", "the body could not be read")
		return
	}
	var req request
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		httpio.WriteErrorJSON(w, http.StatusBadRequest, "invalid_body", "the body is not an event: "+err.Error())
		return
	}
	// The type first: a caller learns nothing about the shape of events it may not post.
	if !slices.Contains(h.sources[caller.Username], req.EventType) {
		h.logger.Warn("platform events: event type not allowed for the caller", "caller", caller.Username, "event_type", req.EventType)
		httpio.WriteErrorJSON(w, http.StatusForbidden, "event_type_not_allowed", caller.Username+" may not post "+req.EventType)
		return
	}
	if msg := invalid(req); msg != "" {
		httpio.WriteErrorJSON(w, http.StatusBadRequest, "invalid_event", msg)
		return
	}
	created, err := h.store.Append(r.Context(), store.PlatformEvent{
		Source:         caller.Username,
		IdempotencyKey: req.IdempotencyKey,
		EventType:      req.EventType,
		TenantID:       req.TenantID,
		CorrelationID:  req.CorrelationID,
		Payload:        req.Payload,
	})
	if errors.Is(err, store.ErrUnknownTenant) {
		httpio.WriteErrorJSON(w, http.StatusNotFound, "tenant_not_found", "no tenant "+req.TenantID)
		return
	}
	if err != nil {
		// The event may or may not be recorded; the caller posts it again with the same key.
		h.logger.Error("platform events: append failed", "caller", caller.Username, "event_type", req.EventType, "tenant_id", req.TenantID, "error", err)
		httpio.WriteErrorJSON(w, http.StatusServiceUnavailable, "event_not_recorded", "the event could not be recorded; post it again with the same idempotency_key")
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		h.logger.Info("platform events: recorded", "caller", caller.Username, "event_type", req.EventType, "tenant_id", req.TenantID, "idempotency_key", req.IdempotencyKey)
	}
	httpio.WriteJSON(w, status, map[string]bool{"created": created})
}

// invalid names what is wrong with the event, or "" when nothing is. The payload is what the
// console delivers as the webhook body, so it is an object that names its own event, as the
// deploy events do. Its event_id is the platform's to write (a trigger stamps it): a service
// that sends one is told so rather than have it replaced.
func invalid(req request) string {
	switch {
	case req.IdempotencyKey == "" || len(req.IdempotencyKey) > maxKeyLength || !idempotencyKey.MatchString(req.IdempotencyKey):
		return "idempotency_key is 1 to 200 characters of letters, digits and ._:/@+-"
	case req.EventType == "":
		return "event_type is required"
	case req.TenantID == "":
		return "tenant_id is required"
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(req.Payload, &payload); err != nil || payload == nil {
		return "payload is a JSON object"
	}
	var named string
	if err := json.Unmarshal(payload["event"], &named); err != nil || named != req.EventType {
		return `payload.event names the event_type, as every webhook body does`
	}
	if _, ok := payload[store.EventIDField]; ok {
		return `payload.event_id is the event's id, which the platform assigns when it records the event`
	}
	return ""
}
