// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	goJWT "github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const testMetadataURL = "https://mcp.example.test/.well-known/oauth-protected-resource/mcp"

type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}

type harness struct {
	issuer *issuerKeys
	engine *fakeEngine
	srv    *httptest.Server
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{issuer: newIssuerKeys(t), engine: newFakeEngine(t)}
	e, _ := newTestEngine(t, h.engine)
	handler, err := NewHandler(Config{
		Verifier:            NewTokenVerifier(h.issuer.jwks.URL, testIssuer, testResource),
		Engine:              e,
		ResourceMetadataURL: testMetadataURL,
		Version:             "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	h.srv = httptest.NewServer(handler)
	t.Cleanup(h.srv.Close)
	return h
}

func (h *harness) connect(t *testing.T, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   h.srv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: bearer{token: token, next: http.DefaultTransport}},
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (*mcp.CallToolResult, string) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	var text strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	return res, text.String()
}

// A client without a token learns where to sign in (MCP authorization, RFC 9728).
func TestARequestWithoutATokenPointsAtTheResourceMetadata(t *testing.T) {
	h := newHarness(t)
	resp, err := http.Post(h.srv.URL+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	if got := resp.Header.Get("WWW-Authenticate"); !strings.Contains(got, `resource_metadata="`+testMetadataURL+`"`) {
		t.Errorf("WWW-Authenticate = %q, want the resource metadata URL", got)
	}
	if h.engine.count() != 0 {
		t.Error("the engine was called for an unauthenticated request")
	}
}

func TestAnInvalidTokenIsRefusedBeforeAnyTool(t *testing.T) {
	h := newHarness(t)
	tok := h.issuer.token(t, func(c goJWT.MapClaims) { c["aud"] = []string{"loop-runtime-engine"} })
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL+"/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(resp.Header.Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Errorf("status = %d, WWW-Authenticate = %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
}

func TestWhoamiAnswersForTheTokensUserAndTeam(t *testing.T) {
	h := newHarness(t)
	h.engine.on(http.MethodGet, "/api/v1/auth/whoami", http.StatusOK, `{"user_id":"user-1","email":"user@example.test","role":"admin","active_team":"tn-1"}`)
	cs := h.connect(t, h.issuer.token(t, nil))

	res, text := callTool(t, cs, "whoami", nil)
	if res.IsError {
		t.Fatalf("whoami failed: %s", text)
	}
	var who map[string]any
	if err := json.Unmarshal([]byte(text), &who); err != nil {
		t.Fatalf("whoami text is not JSON: %s", text)
	}
	if who["active_team"] != "tn-1" || who["role"] != "admin" || who["client_id"] != "dcr-client-1" {
		t.Errorf("whoami = %v", who)
	}
	if scopes, _ := who["granted_scopes"].([]any); len(scopes) != 3 {
		t.Errorf("granted_scopes = %v, want the token's three scopes", who["granted_scopes"])
	}
	call := h.engine.last(t)
	if call.Header.Get("X-Loop-Runtime-Tenant") != "tn-1" || call.Header.Get("X-Loop-Runtime-User-ID") != "user-1" {
		t.Errorf("engine identity = %q / %q", call.Header.Get("X-Loop-Runtime-User-ID"), call.Header.Get("X-Loop-Runtime-Tenant"))
	}
}

func TestToolsListMarksWhatEachToolDoes(t *testing.T) {
	h := newHarness(t)
	cs := h.connect(t, h.issuer.token(t, nil))
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	tools := map[string]*mcp.Tool{}
	for _, tool := range res.Tools {
		tools[tool.Name] = tool
		// No tool can name a team or a user: both come from the token only.
		raw, _ := json.Marshal(tool.InputSchema)
		for _, forbidden := range []string{`"tenant`, `"team`, `"user_id"`} {
			if strings.Contains(string(raw), forbidden) {
				t.Errorf("%s input schema has %s: %s", tool.Name, forbidden, raw)
			}
		}
	}
	for _, name := range []string{"whoami", "list_projects", "get_project_status", "list_builds", "get_build_logs", "scale", "rollback", "list_secrets", "set_secret", "add_domain", "delete_project"} {
		if tools[name] == nil {
			t.Errorf("tool %s is missing", name)
		}
	}
	for _, name := range []string{"whoami", "list_projects", "list_secrets"} {
		if tools[name] != nil && !tools[name].Annotations.ReadOnlyHint {
			t.Errorf("%s is not marked read-only", name)
		}
	}
	for _, name := range []string{"delete_project", "delete_environment", "delete_secret", "remove_domain", "rollback", "promote", "cancel_build"} {
		tool := tools[name]
		if tool == nil || tool.Annotations == nil || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint {
			t.Errorf("%s is not marked destructive", name)
		}
	}
}

func TestADestructiveToolNeedsTheDeleteScope(t *testing.T) {
	h := newHarness(t)
	cs := h.connect(t, h.issuer.token(t, nil)) // read and write, no delete

	res, text := callTool(t, cs, "delete_project", map[string]any{"project": "web"})
	if !res.IsError || !strings.Contains(text, "platform.delete") {
		t.Errorf("delete_project without platform.delete: isError=%v text=%q", res.IsError, text)
	}
	if h.engine.count() != 0 {
		t.Error("the engine was called without the scope")
	}

	cs = h.connect(t, h.issuer.token(t, func(c goJWT.MapClaims) { c["scp"] = []string{"platform.read", "platform.delete"} }))
	h.engine.on(http.MethodDelete, "/api/v1/projects/web", http.StatusOK, `{"deleted":true}`)
	if res, text := callTool(t, cs, "delete_project", map[string]any{"project": "web"}); res.IsError {
		t.Errorf("delete_project with platform.delete failed: %s", text)
	}
}

func TestAPlanLimitReachesTheModelAsTheAPIWroteIt(t *testing.T) {
	h := newHarness(t)
	h.engine.on(http.MethodPost, "/api/v1/projects", http.StatusPaymentRequired,
		`{"error":{"code":"PROJECTS_EXCEED_PLAN","message":"The Free plan allows 1 project and you have 1. Upgrade at https://app.example.test/billing"}}`)
	cs := h.connect(t, h.issuer.token(t, nil))

	res, text := callTool(t, cs, "create_project", map[string]any{"name": "second"})
	if !res.IsError || !strings.Contains(text, "402") || !strings.Contains(text, "allows 1 project") || !strings.Contains(text, "https://app.example.test/billing") {
		t.Errorf("isError=%v text=%q", res.IsError, text)
	}
}

func TestRoutesThatRequireAnIdempotencyKeyGetOne(t *testing.T) {
	h := newHarness(t)
	h.engine.on(http.MethodPost, "/api/v1/builds", http.StatusAccepted, `{"build_id":"b-2"}`)
	h.engine.on(http.MethodPost, "/api/v1/domains", http.StatusCreated, `{"ok":true}`)
	cs := h.connect(t, h.issuer.token(t, nil))

	callTool(t, cs, "redeploy", map[string]any{"build_id": "b-1"})
	if h.engine.last(t).Header.Get("Idempotency-Key") == "" {
		t.Error("redeploy sent no Idempotency-Key")
	}
	callTool(t, cs, "add_domain", map[string]any{"domain": "app.example.test", "project": "web", "app": "web", "environment": "production"})
	if h.engine.last(t).Header.Get("Idempotency-Key") == "" {
		t.Error("add_domain sent no Idempotency-Key")
	}
}

func TestSecretValuesTravelOnlyToTheAPI(t *testing.T) {
	h := newHarness(t)
	h.engine.on(http.MethodPost, "/api/v1/secrets", http.StatusOK, `{"name":"API_KEY","environment":"production","app":"web","created":true}`)
	cs := h.connect(t, h.issuer.token(t, nil))

	res, text := callTool(t, cs, "set_secret", map[string]any{"project": "web", "environment": "production", "app": "web", "name": "API_KEY", "value": "s3cr3t-value"})
	if res.IsError || strings.Contains(text, "s3cr3t-value") {
		t.Errorf("isError=%v text=%q", res.IsError, text)
	}
	call := h.engine.last(t)
	if call.RawQuery != "project=web" || !strings.Contains(string(call.Body), `"value":"s3cr3t-value"`) {
		t.Errorf("engine call = %s ? %s body %s", call.Path, call.RawQuery, call.Body)
	}
}

func TestHealthzAnswersWithoutAToken(t *testing.T) {
	h := newHarness(t)
	resp, err := http.Get(h.srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Errorf("healthz = %d %q", resp.StatusCode, body)
	}
}
