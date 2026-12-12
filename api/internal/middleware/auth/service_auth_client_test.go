// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The platform MCP server names the MCP client it acts through in X-Loop-Runtime-Client
// (#390). The header is believed only on a request whose v2 service-auth signature
// verified, since v2 is the version that signs it (#400): on any other request it is the
// caller's own claim, and it is dropped.
func TestTheClientHeaderCountsOnlyOnASignedServiceRequest(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	cases := map[string]struct {
		signed int // 0 unsigned, 1 or 2 the signature version
		client string
		want   string
	}{
		"signed":              {signed: 2, client: "mcp/9e7264a8-7cd0-4df3-9521-2c64cf053e18", want: "mcp/9e7264a8-7cd0-4df3-9521-2c64cf053e18"},
		"signed with v1":      {signed: 1, client: "mcp/c-1", want: ""},
		"unsigned":            {signed: 0, client: "mcp/c-1", want: ""},
		"signed, malformed":   {signed: 2, client: "mcp/<script>", want: ""},
		"signed, no kind":     {signed: 2, client: "c-1", want: ""},
		"signed, without one": {signed: 2, client: "", want: ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			store := &stubMembershipStore{memberships: []TenantMembership{{TenantID: "tn-svc", Role: "admin"}}}
			authn := NewAuthenticator(Config{ServiceSecret: "shared-secret", Ed25519PublicKeys: []ed25519.PublicKey{pub}})
			var seen *UserContext
			handler := authn.MiddlewareWithTTL(&stubValidator{}, store, time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen = GetUserContext(r.Context())
				w.WriteHeader(http.StatusOK)
			}))
			req := httptest.NewRequest(http.MethodPost, "/api/v1/projects", nil)
			req.Header.Set("X-Service-Auth", "shared-secret")
			req.Header.Set("X-Loop-Runtime-User-ID", "svc-user")
			req.Header.Set("X-Loop-Runtime-Tenant", "tn-svc")
			if c.client != "" {
				req.Header.Set("X-Loop-Runtime-Client", c.client)
			}
			switch c.signed {
			case 1:
				signV1(t, req, priv, "nonce-"+name)
			case 2:
				signV2(t, req, priv, "loop-console")
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || seen == nil {
				t.Fatalf("status %d, user context %v", rec.Code, seen)
			}
			if seen.Client != c.want {
				t.Errorf("Client = %q, want %q", seen.Client, c.want)
			}
		})
	}
}
