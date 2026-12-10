// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mcpserver

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
)

type memberOf struct{ tenant string }

func (m memberOf) GetMemberships(context.Context, string) ([]auth.TenantMembership, error) {
	return []auth.TenantMembership{{TenantID: m.tenant, Role: "admin"}}, nil
}

type noTokens struct{}

func (noTokens) ValidateToken(context.Context, string) (*auth.TokenValidationResult, error) {
	return nil, auth.ErrInvalidToken
}

// What the MCP server sends passes the API's own middleware with the MCP key trusted for
// loop-runtime-mcp alone and v2 required, and the API learns the signer and the client.
func TestTheAPIAcceptsTheMCPServersSignedCalls(t *testing.T) {
	mcpPub, mcpPriv, _ := ed25519.GenerateKey(rand.Reader)
	consolePub, _, _ := ed25519.GenerateKey(rand.Reader)
	authn := auth.NewAuthenticator(auth.Config{
		ServiceSecret:      "service-secret",
		Ed25519PublicKeys:  []ed25519.PublicKey{consolePub},
		SignerPublicKeys:   map[string][]ed25519.PublicKey{"loop-runtime-mcp": {mcpPub}},
		RequireSignatureV2: true,
	})
	var seen *auth.UserContext
	var body string
	api := httptest.NewServer(authn.MiddlewareWithTTL(noTokens{}, memberOf{"tn-1"}, time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = auth.GetUserContext(r.Context())
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	})))
	defer api.Close()

	e, err := NewEngine(api.URL, "service-secret", mcpPriv, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := e.Do(context.Background(), testPrincipal, engineRequest{
		Method: http.MethodPost, Path: "/api/v1/projects/web/scale",
		Query: url.Values{"env": {"prod"}}, Body: map[string]int{"replicas": 2},
	})
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if resp.Status != http.StatusOK {
		t.Fatalf("the API answered %d: %s", resp.Status, resp.Body)
	}
	if seen == nil || seen.Signer != "loop-runtime-mcp" || seen.Client != "mcp/dcr-client-1" {
		t.Fatalf("user context %+v; want signer loop-runtime-mcp and client mcp/dcr-client-1", seen)
	}
	if body != `{"replicas":2}` {
		t.Errorf("handler read body %q", body)
	}
}
