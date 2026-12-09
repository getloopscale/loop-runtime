// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package mcpserver is the platform MCP server (#390): the control plane as MCP tools,
// served over Streamable HTTP behind agentgateway at https://mcp.<domain>/mcp. Clients
// sign in through Hydra and loop-console's consent screen; the token they get is bound
// to this server (RFC 8707 audience) and names the user, the team and the scopes.
//
// The server never forwards that token: the MCP spec forbids token passthrough. It calls
// loop-runtime-api through the signed service path with the user and team it validated,
// and the API keeps deciding the role from the database.
package mcpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/getloopscale/contracts/jwt"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

// Principal is who a tool call acts for, taken from a validated token only.
type Principal struct {
	UserID    string
	TenantID  string
	AccountID string
	Email     string
	// ClientID is the OAuth client that holds the token, such as an MCP client that
	// registered itself; the API records it in the audit log.
	ClientID string
	Scopes   []string
}

// HasScope reports whether the token granted scope.
func (p Principal) HasScope(scope string) bool {
	for _, s := range p.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

const principalKey = "loopscale.principal"

// TokenVerifier validates Hydra access tokens issued for this server.
type TokenVerifier struct {
	validator *jwt.Validator
}

// NewTokenVerifier accepts RS256 tokens from issuer (compared byte for byte) whose
// audience contains resource, verified with the keys at jwksURL.
func NewTokenVerifier(jwksURL, issuer, resource string) *TokenVerifier {
	return &TokenVerifier{validator: jwt.NewValidatorWithAudiences(jwksURL, issuer, []string{resource})}
}

// accessTokenExtras are the claims jwt.Claims does not read: Hydra emits the scopes as a
// list in `scp` (strategies.jwt.scope_claim: list) and the client in `client_id`.
type accessTokenExtras struct {
	Scp      []string `json:"scp"`
	ClientID string   `json:"client_id"`
}

// Verify is an auth.TokenVerifier. Every refusal wraps auth.ErrInvalidToken, so the
// client gets 401 with the resource metadata and signs in again.
func (v *TokenVerifier) Verify(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	claims, err := v.validator.Validate(token)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", auth.ErrInvalidToken, err)
	}
	if claims.Subject == "" {
		return nil, fmt.Errorf("%w: token has no subject", auth.ErrInvalidToken)
	}
	tenant := claims.ResolvedTenantID()
	if tenant == "" {
		return nil, fmt.Errorf("%w: token names no team", auth.ErrInvalidToken)
	}
	// The signature, issuer, audience and expiry are verified above; the payload is
	// read again only for the two claims jwt.Claims does not map.
	var extras accessTokenExtras
	parts := strings.Split(token, ".")
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(raw, &extras) != nil {
		return nil, fmt.Errorf("%w: unreadable token payload", auth.ErrInvalidToken)
	}
	email := claims.Email
	if email == "" {
		email = claims.Ext.Email
	}
	p := Principal{
		UserID:    claims.Subject,
		TenantID:  tenant,
		AccountID: claims.ResolvedAccountID(),
		Email:     email,
		ClientID:  extras.ClientID,
		Scopes:    extras.Scp,
	}
	info := &auth.TokenInfo{
		Scopes: p.Scopes,
		UserID: p.UserID,
		Extra:  map[string]any{principalKey: p},
	}
	if claims.ExpiresAt != nil {
		info.Expiration = claims.ExpiresAt.Time
	}
	return info, nil
}

func principalFromTokenInfo(info *auth.TokenInfo) (Principal, bool) {
	if info == nil {
		return Principal{}, false
	}
	p, ok := info.Extra[principalKey].(Principal)
	return p, ok
}

// PrincipalFromContext returns the principal of the request a tool call belongs to.
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	return principalFromTokenInfo(auth.TokenInfoFromContext(ctx))
}
