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
// asked for the deletion. A trusted service's request is checked as on every route, and its user
// is taken without the team it names.
func (a *Authenticator) IdentityOnly(validator TokenValidator) func(http.Handler) http.Handler {
	cache := &sync.Map{}
	var cacheSize atomic.Int64
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// A trusted service acting for a user (the console, the MCP server, the journeys):
			// the shared secret and the signature, as on every other route, and the user it
			// names, with no team resolved from it.
			if serviceAuth := r.Header.Get("X-Service-Auth"); serviceAuth != "" {
				userID := r.Header.Get("X-Loop-Runtime-User-ID")
				tenantID := r.Header.Get("X-Loop-Runtime-Tenant")
				if !a.validateServiceAuth(serviceAuth) || userID == "" || tenantID == "" {
					a.emitFailure(r, AuthFailureServiceMismatch, "invalid X-Service-Auth on a route that resolves no team", nil)
					writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "Invalid service authentication")
					return
				}
				client, signer, ok := a.verifiedService(w, r, userID, tenantID)
				if !ok {
					return
				}
				markAuthenticated(r.Context())
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userContextKey, &UserContext{
					UserID: userID, Email: r.Header.Get("X-Loop-Runtime-Email"), Client: client, Signer: signer,
				})))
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
