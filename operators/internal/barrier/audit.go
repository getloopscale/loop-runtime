// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

// AuditEvent is one event of the API server's audit log, reduced to what correlates it with
// an attempt.
type AuditEvent struct {
	AuditID     string
	Stage       string
	Verb        string
	APIGroup    string
	Resource    string
	Subresource string
	Namespace   string
	Name        string
	Code        int
	// Reason, Message and Causes are those of the status that ended the request, which the API
	// server records at every audit level from Metadata up: they tell a refusal of the
	// admission chain from another answer with the same code.
	Reason  metav1.StatusReason
	Message string
	Causes  []metav1.StatusCause
	// User is the authenticated username of the request.
	User string
	// Annotations are the audit annotations of the event: admission webhooks write theirs
	// here at every audit level.
	Annotations map[string]string
}

// Audit stages: the first of a request, and those that end it.
const (
	StageRequestReceived  = "RequestReceived"
	StageResponseComplete = "ResponseComplete"
	StagePanic            = "Panic"
)

// AuditLog reads the API server's audit log. An empty answer means the log holds none yet:
// the source may be late (EKS delivers control plane logs to CloudWatch minutes later, best
// effort), and that is never read as "the request did not happen".
type AuditLog interface {
	// Events returns the events the API server logged for one Audit-ID.
	Events(ctx context.Context, auditID string) ([]AuditEvent, error)
	// Annotated returns every event, at every stage, of the requests whose audit event
	// carries the annotation key. A controller's attempt is found this way: its ID is the
	// admission request's UID, which the audit log does not carry, and the controllers'
	// webhook names it in an annotation (ControllerAuditAnnotation).
	Annotated(ctx context.Context, key string) ([]AuditEvent, error)
}

// ErrSecondAttempt is returned by the transport instead of sending a second request for one
// attempt. client-go sends a request again after a 429 or 5xx with Retry-After, and an
// exec credential plugin after a 401; under one Audit-ID, the first answer would then hide a
// later attempt that is still in flight.
var ErrSecondAttempt = errors.New("the attempt already sent its request")

type attemptKey struct{}

type attempt struct {
	id   string
	sent atomic.Bool
}

// WithAuditID returns a context whose requests carry id as their Audit-ID, and allows one
// request for it.
func WithAuditID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, attemptKey{}, &attempt{id: id})
}

// AttemptIDOf returns the attempt ID ctx carries, set by WithAuditID.
func AttemptIDOf(ctx context.Context) (string, bool) {
	a, ok := ctx.Value(attemptKey{}).(*attempt)
	if !ok {
		return "", false
	}
	return a.id, true
}

// headerAuditID is the header the API server takes the audit ID of a request from.
const headerAuditID = "Audit-ID"

// SendAuditIDs makes every request of cfg carry the Audit-ID its context holds, sends at most
// one request per attempt and removes Retry-After from the answers to attempts, so
// client-go returns the error instead of sending the request again.
func SendAuditIDs(cfg *rest.Config) {
	previous := cfg.WrapTransport
	cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		if previous != nil {
			rt = previous(rt)
		}
		return auditIDTransport{next: rt}
	}
}

type auditIDTransport struct{ next http.RoundTripper }

func (t auditIDTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	a, ok := req.Context().Value(attemptKey{}).(*attempt)
	if !ok {
		return t.next.RoundTrip(req)
	}
	if !a.sent.CompareAndSwap(false, true) {
		return nil, fmt.Errorf("%w: attempt %s, %s %s", ErrSecondAttempt, a.id, req.Method, req.URL.Path)
	}
	out := req.Clone(req.Context())
	out.Header.Set(headerAuditID, a.id)
	resp, err := t.next.RoundTrip(out)
	if resp != nil {
		resp.Header.Del("Retry-After")
	}
	return resp, err
}
