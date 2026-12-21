// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"net/http"

	"k8s.io/client-go/rest"
)

// AuditLog gives the outcome of a request the API server finished, by its Audit-ID.
type AuditLog interface {
	// Outcome returns the response code of the request and whether the API server logged
	// its end (stage ResponseComplete).
	Outcome(ctx context.Context, auditID string) (code int, found bool, err error)
}

type auditIDKey struct{}

// WithAuditID returns a context whose requests carry id as their Audit-ID, so the API
// server's audit log names the journal operation that sent them.
func WithAuditID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, auditIDKey{}, id)
}

// headerAuditID is the header the API server takes the audit ID of a request from.
const headerAuditID = "Audit-ID"

// SendAuditIDs makes every request of cfg carry the Audit-ID its context holds.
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
	id, ok := req.Context().Value(auditIDKey{}).(string)
	if !ok || id == "" {
		return t.next.RoundTrip(req)
	}
	out := req.Clone(req.Context())
	out.Header.Set(headerAuditID, id)
	return t.next.RoundTrip(out)
}
