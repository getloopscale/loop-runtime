// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package webhook handles incoming GitHub App webhook events.
// Validates HMAC-SHA256 signatures, records each delivery in a durable inbox
// (ports.WebhookInbox), and a fixed pool of workers dispatches what the inbox
// holds to typed handlers for push, pull_request, and installation events.
package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

const (
	maxBodySize     = 10 * 1024 * 1024 // 10MB
	signatureHeader = "X-Hub-Signature-256"
	eventHeader     = "X-GitHub-Event"
	deliveryHeader  = "X-GitHub-Delivery"
)

// dispatchTimeout bounds one attempt at a delivery. The handler has already
// answered GitHub, so nothing else would stop a stuck dispatch. A push may wait
// 20 minutes for an environment that is deploying (github.AutoDeployConfig
// BusyWait), and its deploy runs inside the dispatch, so the bound covers it.
const dispatchTimeout = 25 * time.Minute

// PushHandler is called when a push event is received.
type PushHandler func(ctx context.Context, event PushEvent) error

// PullRequestHandler is called when a pull_request event is received.
type PullRequestHandler func(ctx context.Context, event PullRequestEvent) error

// InstallationHandler is called when an installation event is received.
type InstallationHandler func(ctx context.Context, event InstallationEvent) error

// Handler receives GitHub webhook events, validates signatures, and dispatches.
type Handler struct {
	secret         []byte
	logger         *slog.Logger
	lifetime       context.Context
	inbox          ports.WebhookInbox
	cfg            Config
	wake           chan struct{}
	started        sync.Once
	running        sync.WaitGroup
	onPush         PushHandler
	onPullRequest  PullRequestHandler
	onInstallation InstallationHandler
}

// NewHandler creates a webhook handler with the given HMAC secret, recording
// deliveries in inbox. lifetime is the server's: the workers stop with it and
// every dispatch derives its context from it, so shutdown cancels in-flight
// processing and gives the delivery back to the inbox. Start runs the workers.
func NewHandler(lifetime context.Context, secret string, logger *slog.Logger, inbox ports.WebhookInbox, cfg Config) *Handler {
	cfg = cfg.withDefaults()
	return &Handler{
		secret:   []byte(secret),
		logger:   logger,
		lifetime: lifetime,
		inbox:    inbox,
		cfg:      cfg,
		wake:     make(chan struct{}, cfg.Workers),
	}
}

// OnPush registers a handler for push events.
func (h *Handler) OnPush(fn PushHandler) *Handler {
	h.onPush = fn
	return h
}

// OnPullRequest registers a handler for pull_request events.
func (h *Handler) OnPullRequest(fn PullRequestHandler) *Handler {
	h.onPullRequest = fn
	return h
}

// OnInstallation registers a handler for installation events.
func (h *Handler) OnInstallation(fn InstallationHandler) *Handler {
	h.onInstallation = fn
	return h
}

// ServeHTTP handles POST /api/v1/webhooks/github.
// Validates HMAC-SHA256 and records the delivery in the inbox before it
// answers: 200 once the delivery is recorded (or was already, for a copy GitHub
// sent again), 503 when the inbox cannot record it, so the delivery shows as
// failed in GitHub and can be redelivered. Processing happens in the workers.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	deliveryID := r.Header.Get(deliveryHeader)
	eventType := r.Header.Get(eventHeader)
	signature := r.Header.Get(signatureHeader)

	// Plan J-09 T4.1 (2026-06-05): wire X-GitHub-Delivery as the
	// correlation_id so downstream logs (autodeploy, build submit,
	// release activation) share a single key per delivery. Falls back
	// to any X-Correlation-Id a front-proxy already injected.
	correlationID := deliveryID
	if correlationID == "" {
		correlationID = r.Header.Get("X-Correlation-Id")
	}
	log := h.logger.With(
		"delivery_id", deliveryID,
		"event", eventType,
		"correlation_id", correlationID,
	)

	// Validate signature presence
	if signature == "" {
		log.Warn("webhook: missing signature header")
		// Plan J-09 T4.2: status=invalid_signature so SLO queries can
		// surface attacker probes / misconfigured secret separately
		// from real traffic.
		metrics.GitHubWebhookDeliveriesTotal.WithLabelValues(eventType, "invalid_signature").Inc()
		http.Error(w, "Missing signature", http.StatusUnauthorized)
		return
	}

	// Read body (limited to maxBodySize)
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodySize))
	if err != nil {
		log.Error("webhook: read body failed", "error", err)
		metrics.GitHubWebhookDeliveriesTotal.WithLabelValues(eventType, "read_error").Inc()
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	// Validate HMAC-SHA256
	if !h.validateSignature(body, signature) {
		log.Warn("webhook: invalid signature")
		metrics.GitHubWebhookDeliveriesTotal.WithLabelValues(eventType, "invalid_signature").Inc()
		http.Error(w, "Invalid signature", http.StatusForbidden)
		return
	}

	// The delivery id is what the inbox deduplicates on; GitHub sends it on
	// every delivery.
	if deliveryID == "" {
		log.Warn("webhook: missing delivery id header")
		metrics.GitHubWebhookDeliveriesTotal.WithLabelValues(eventType, "missing_delivery_id").Inc()
		http.Error(w, "Missing "+deliveryHeader, http.StatusBadRequest)
		return
	}

	_, span := otel.Tracer("loop-runtime-api").Start(r.Context(), "loop-runtime.api.webhook.github.receive",
		trace.WithAttributes(
			attribute.String("loop-runtime.webhook.event_type", eventType),
			attribute.String("loop-runtime.webhook.delivery_id", deliveryID),
		))
	defer span.End()

	log.Info("webhook: event received", "size", len(body))

	accepted, err := h.inbox.Accept(r.Context(), deliveryID, eventType, deliverySubject(eventType, body), body)
	if err != nil {
		log.Error("webhook: the inbox could not record the delivery", "error", err)
		metrics.GitHubWebhookDeliveriesTotal.WithLabelValues(eventType, "inbox_error").Inc()
		http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !accepted {
		log.Info("webhook: delivery already recorded, not processed again")
		metrics.GitHubWebhookDeliveriesTotal.WithLabelValues(eventType, "duplicate").Inc()
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"ok":true,"duplicate":true}`)
		return
	}
	metrics.GitHubWebhookDeliveriesTotal.WithLabelValues(eventType, "accepted").Inc()
	h.signal()

	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `{"ok":true}`)
}

// validateSignature checks HMAC-SHA256 signature.
// GitHub sends: sha256=<hex-encoded HMAC>
func (h *Handler) validateSignature(body []byte, signature string) bool {
	if !strings.HasPrefix(signature, "sha256=") {
		return false
	}
	sigHex := strings.TrimPrefix(signature, "sha256=")
	sigBytes, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}

	mac := hmac.New(sha256.New, h.secret)
	mac.Write(body)
	expected := mac.Sum(nil)

	return hmac.Equal(sigBytes, expected)
}

// errUndecodable is a delivery whose payload is not the event it claims to be:
// no later attempt reads it differently.
var errUndecodable = errors.New("the payload does not decode")

// dispatch routes the event to its handler under ctx and returns what the
// handler returned. An event nobody handles is done.
func (h *Handler) dispatch(ctx context.Context, eventType string, body []byte) error {
	switch eventType {
	case "push":
		if h.onPush == nil {
			return nil
		}
		var event PushEvent
		if err := json.Unmarshal(body, &event); err != nil {
			return fmt.Errorf("parse push event: %w: %w", errUndecodable, err)
		}
		if err := h.onPush(ctx, event); err != nil {
			return fmt.Errorf("push handler for %s: %w", event.Repository.FullName, err)
		}
	case "pull_request":
		if h.onPullRequest == nil {
			return nil
		}
		var event PullRequestEvent
		if err := json.Unmarshal(body, &event); err != nil {
			return fmt.Errorf("parse pull_request event: %w: %w", errUndecodable, err)
		}
		if err := h.onPullRequest(ctx, event); err != nil {
			return fmt.Errorf("pull_request handler for %s: %w", event.Repository.FullName, err)
		}
	case "installation":
		if h.onInstallation == nil {
			return nil
		}
		var event InstallationEvent
		if err := json.Unmarshal(body, &event); err != nil {
			return fmt.Errorf("parse installation event: %w: %w", errUndecodable, err)
		}
		if err := h.onInstallation(ctx, event); err != nil {
			return fmt.Errorf("installation handler: %w", err)
		}
	}
	return nil
}
