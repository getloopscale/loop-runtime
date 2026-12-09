// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mcpserver

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	goJWT "github.com/golang-jwt/jwt/v5"
)

const (
	testIssuer   = "https://auth.example.test/"
	testResource = "https://mcp.example.test/mcp"
	testKID      = "test-key"
)

// issuerKeys is a Hydra stand-in: an RSA key and the JWKS endpoint that publishes it.
type issuerKeys struct {
	key  *rsa.PrivateKey
	jwks *httptest.Server
}

func newIssuerKeys(t *testing.T) *issuerKeys {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ik := &issuerKeys{key: key}
	ik.jwks = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": testKID, "alg": "RS256", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	}))
	t.Cleanup(ik.jwks.Close)
	return ik
}

// token signs claims the way Hydra does: RS256, kid in the header, scopes in `scp`.
func (ik *issuerKeys) token(t *testing.T, mutate func(goJWT.MapClaims)) string {
	t.Helper()
	claims := goJWT.MapClaims{
		"iss":       testIssuer,
		"aud":       []string{testResource},
		"sub":       "user-1",
		"exp":       time.Now().Add(time.Hour).Unix(),
		"iat":       time.Now().Unix(),
		"scp":       []string{"openid", "platform.read", "platform.write"},
		"client_id": "dcr-client-1",
		"tenant_id": "tn-1",
		"email":     "user@example.test",
		"ext":       map[string]any{"tenant_id": "tn-1"},
	}
	if mutate != nil {
		mutate(claims)
	}
	tok := goJWT.NewWithClaims(goJWT.SigningMethodRS256, claims)
	tok.Header["kid"] = testKID
	s, err := tok.SignedString(ik.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
