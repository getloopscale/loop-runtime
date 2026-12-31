// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// IdentityOnly authenticates a user's Bearer token and puts the user in the request context with
// no team. It is for a route that authorizes the caller against the team in its path, which the
// route resolves itself: GET /api/v1/tenants/{id}/deletion, whose team the purge may have removed
// with every membership (#2030), so resolving the caller's team first would refuse the user who
// asked for the deletion. A service-auth request is refused: the route takes a user's token.
func (a *Authenticator) IdentityOnly(validator TokenValidator) func(http.Handler) http.Handler {
	cache := &sync.Map{}
	var cacheSize atomic.Int64
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Service-Auth") != "" {
				a.emitFailure(r, AuthFailureServiceMismatch, "X-Service-Auth on a route that takes a user's token", nil)
				writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "This route takes a user's token: Authorization: Bearer <token>")
				return
			}
			authHeader := r.Header.Get("Authorization")
			if authHeader == "" || !strings.HasPrefix(authHeader, "Bearer ") {
				a.emitFailure(r, AuthFailureTokenInvalid, "missing or malformed Authorization header", nil)
				writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "Missing or invalid Authorization header. Use: Authorization: Bearer <token>")
				return
			}
			result, err := validateWithCache(r.Context(), validator, cache, &cacheSize, strings.TrimPrefix(authHeader, "Bearer "), 5*time.Minute)
			if err != nil {
				if errors.Is(err, ErrInvalidToken) {
					a.emitFailure(r, AuthFailureTokenInvalid, err.Error(), nil)
					writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "Invalid or expired token")
				} else {
					writeError(w, http.StatusServiceUnavailable, "AUTH_SERVICE_UNAVAILABLE", "Authentication service is temporarily unavailable")
				}
				return
			}
			markAuthenticated(r.Context())
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userContextKey, &UserContext{UserID: result.UserID, Email: result.Email})))
		})
	}
}
