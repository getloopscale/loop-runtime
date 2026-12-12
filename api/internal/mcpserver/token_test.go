// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mcpserver

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	goJWT "github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

// The gateway checks the token first, and the server checks it again: a token reaches
// the server only through the gateway, but the server never relies on that (#390).

func TestAValidTokenBecomesThePrincipal(t *testing.T) {
	ik := newIssuerKeys(t)
	v := NewTokenVerifier(ik.jwks.URL, testIssuer, testResource)

	info, err := v.Verify(context.Background(), ik.token(t, nil), nil)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	p, ok := principalFromTokenInfo(info)
	if !ok {
		t.Fatal("no principal in the token info")
	}
	if p.UserID != "user-1" || p.TenantID != "tn-1" || p.Email != "user@example.test" || p.ClientID != "dcr-client-1" {
		t.Errorf("principal = %+v", p)
	}
	if !slices.Equal(p.Scopes, []string{"openid", "platform.read", "platform.write"}) || !slices.Equal(info.Scopes, p.Scopes) {
		t.Errorf("scopes = %v / %v, want the scp claim", p.Scopes, info.Scopes)
	}
	if info.Expiration.Before(time.Now()) {
		t.Errorf("expiration = %v", info.Expiration)
	}
}

func TestTheTenantMayComeFromExtOnly(t *testing.T) {
	ik := newIssuerKeys(t)
	v := NewTokenVerifier(ik.jwks.URL, testIssuer, testResource)

	info, err := v.Verify(context.Background(), ik.token(t, func(c goJWT.MapClaims) { delete(c, "tenant_id") }), nil)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if p, _ := principalFromTokenInfo(info); p.TenantID != "tn-1" {
		t.Errorf("tenant = %q, want tn-1 from ext", p.TenantID)
	}
}

func TestTokensTheServerMustRefuse(t *testing.T) {
	ik := newIssuerKeys(t)
	other := newIssuerKeys(t)
	v := NewTokenVerifier(ik.jwks.URL, testIssuer, testResource)

	cases := map[string]string{
		"engine audience": ik.token(t, func(c goJWT.MapClaims) { c["aud"] = []string{"loop-runtime-engine"} }),
		"other issuer":    ik.token(t, func(c goJWT.MapClaims) { c["iss"] = "https://evil.example.test/" }),
		"expired":         ik.token(t, func(c goJWT.MapClaims) { c["exp"] = time.Now().Add(-time.Minute).Unix() }),
		"no tenant": ik.token(t, func(c goJWT.MapClaims) {
			delete(c, "tenant_id")
			delete(c, "ext")
		}),
		"no subject":     ik.token(t, func(c goJWT.MapClaims) { delete(c, "sub") }),
		"foreign key":    other.token(t, nil),
		"not a jwt":      "opaque-token",
		"unsigned token": unsignedToken(t),
	}
	for name, tok := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := v.Verify(context.Background(), tok, nil)
			if !errors.Is(err, auth.ErrInvalidToken) {
				t.Errorf("Verify error = %v, want auth.ErrInvalidToken", err)
			}
		})
	}
}

func unsignedToken(t *testing.T) string {
	t.Helper()
	tok := goJWT.NewWithClaims(goJWT.SigningMethodNone, goJWT.MapClaims{"iss": testIssuer, "aud": testResource, "sub": "user-1", "tenant_id": "tn-1", "exp": time.Now().Add(time.Hour).Unix()})
	s, err := tok.SignedString(goJWT.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
