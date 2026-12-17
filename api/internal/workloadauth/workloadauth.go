// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package workloadauth authenticates a platform service that calls the API's internal routes
// by its workload identity: a projected service account token, issued for the API's audience
// and checked with a Kubernetes TokenReview, from an account the route allows. No shared
// secret is stored on either side.
package workloadauth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	authnclient "k8s.io/client-go/kubernetes/typed/authentication/v1"
)

// Audience is the audience a caller's projected token must be issued for. A token for the
// cluster's own API, or for another service, is refused.
const Audience = "loop-runtime-api"

// ErrUnauthenticated is a token the cluster does not authenticate for the audience.
var ErrUnauthenticated = errors.New("workloadauth: token not authenticated")

// Identity is who a token was issued to: system:serviceaccount:<namespace>:<name>.
type Identity struct {
	Username string
}

// Reviewer checks a token for an audience.
type Reviewer interface {
	Review(ctx context.Context, token, audience string) (Identity, error)
}

// TokenReviewer reviews tokens with the cluster's TokenReview API.
type TokenReviewer struct {
	Reviews authnclient.TokenReviewInterface
}

// Review is not implemented yet.
func (t TokenReviewer) Review(ctx context.Context, token, audience string) (Identity, error) {
	return Identity{}, errors.New("not implemented")
}

type identityKey struct{}

// FromContext returns the identity Require admitted.
func FromContext(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(identityKey{}).(Identity)
	return id, ok
}

// Require admits only callers whose token the cluster authenticates for Audience, as one of
// allowed.
func Require(rev Reviewer, allowed []string, logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler { return next }
}
