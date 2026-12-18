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
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	authnclient "k8s.io/client-go/kubernetes/typed/authentication/v1"

	"github.com/getloopscale/loop-runtime/api/internal/httpio"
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

// Review asks the cluster whether token is valid for audience. A token the cluster does not
// authenticate, or authenticates for other audiences only, is ErrUnauthenticated; a review
// that could not run is another error.
func (t TokenReviewer) Review(ctx context.Context, token, audience string) (Identity, error) {
	review, err := t.Reviews.Create(ctx, &authnv1.TokenReview{
		Spec: authnv1.TokenReviewSpec{Token: token, Audiences: []string{audience}},
	}, metav1.CreateOptions{})
	if err != nil {
		return Identity{}, fmt.Errorf("workloadauth: token review: %w", err)
	}
	if !review.Status.Authenticated {
		return Identity{}, fmt.Errorf("%w: %s", ErrUnauthenticated, review.Status.Error)
	}
	if !slices.Contains(review.Status.Audiences, audience) {
		return Identity{}, fmt.Errorf("%w: issued for %v, not %s", ErrUnauthenticated, review.Status.Audiences, audience)
	}
	return Identity{Username: review.Status.User.Username}, nil
}

type identityKey struct{}

// FromContext returns the identity Require admitted.
func FromContext(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(identityKey{}).(Identity)
	return id, ok
}

// Require admits only callers whose token the cluster authenticates for Audience, as one of
// allowed, and puts their identity in the request context. No token or an unauthenticated one
// is 401, an account outside allowed 403. A review that could not run is 503: the token may
// be valid, and the caller should keep what it knew rather than act as if refused.
func Require(rev Reviewer, allowed []string, logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok || strings.TrimSpace(token) == "" {
				httpio.WriteErrorJSON(w, http.StatusUnauthorized, "unauthorized", "a projected service account token is required")
				return
			}
			id, err := rev.Review(r.Context(), strings.TrimSpace(token), Audience)
			if errors.Is(err, ErrUnauthenticated) {
				logger.Warn("internal route: token not authenticated", "path", r.URL.Path, "error", err)
				httpio.WriteErrorJSON(w, http.StatusUnauthorized, "unauthorized", "the token is not valid for "+Audience)
				return
			}
			if err != nil {
				logger.Error("internal route: token review failed", "path", r.URL.Path, "error", err)
				httpio.WriteErrorJSON(w, http.StatusServiceUnavailable, "identity_check_unavailable", "the caller's identity could not be checked; retry")
				return
			}
			if !slices.Contains(allowed, id.Username) {
				logger.Warn("internal route: service account not allowed", "path", r.URL.Path, "caller", id.Username)
				httpio.WriteErrorJSON(w, http.StatusForbidden, "forbidden", id.Username+" may not call this route")
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, id)))
		})
	}
}
