// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mcpserver

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	goJWT "github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/getloopscale/contracts/serviceauth"
)

func newSandboxHarness(t *testing.T) (*harness, *fakeEngine, ed25519.PublicKey) {
	t.Helper()
	h := &harness{issuer: newIssuerKeys(t), engine: newFakeEngine(t)}
	sandbox := newFakeEngine(t)
	e, pub := newTestEngine(t, h.engine)
	sb, err := NewSandboxClient(sandbox.srv.URL, e.key, nil)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(Config{
		Verifier: NewTokenVerifier(h.issuer.jwks.URL, testIssuer, testResource), Engine: e, Sandboxes: sb,
		ResourceMetadataURL: testMetadataURL, Version: "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	h.srv = httptest.NewServer(handler)
	t.Cleanup(h.srv.Close)
	return h, sandbox, pub
}

func allScopes(c goJWT.MapClaims) {
	c["scp"] = []string{"platform.read", "platform.write", "platform.delete"}
}

// The sandbox service trusts a signed forward alone (LOOPSANDBOX_AUTH=gateway). The calls carry
// the token's user and team, signed, and never the shared secret of loop-runtime-api.
func TestSandboxToolsCallTheSandboxAPIAsTheTokensUserWithoutTheAPISecret(t *testing.T) {
	h, sandbox, pub := newSandboxHarness(t)
	sandbox.on(http.MethodPost, "/v1/sandboxes", http.StatusCreated, `{"id":"sbx_1","state":"running"}`)
	cs := h.connect(t, h.issuer.token(t, allScopes))

	res, text := callTool(t, cs, "create_sandbox", map[string]any{"template": "python", "ttl_seconds": 600, "env": map[string]any{"MODE": "test"}})
	if res.IsError || !strings.Contains(text, "sbx_1") {
		t.Fatalf("create_sandbox: %s", text)
	}
	call := sandbox.last(t)
	if call.Header.Get("X-Service-Auth") != "" {
		t.Error("the loop-runtime-api secret was sent to the sandbox service")
	}
	if call.Header.Get("X-Loop-Runtime-User-ID") == "" || call.Header.Get("X-Loop-Runtime-Tenant") == "" {
		t.Errorf("identity headers missing: %v", call.Header)
	}
	assertSigned(t, call, pub)
	var body map[string]any
	if err := json.Unmarshal(call.Body, &body); err != nil {
		t.Fatal(err)
	}
	if body["template"] != "python" || body["ttl_seconds"] != float64(600) {
		t.Errorf("body = %s", call.Body)
	}
	if h.engine.count() != 0 {
		t.Error("loop-runtime-api was called for a sandbox")
	}
}

func TestRunCommandReturnsTheExitCodeAndBoundedOutput(t *testing.T) {
	h, sandbox, _ := newSandboxHarness(t)
	big := strings.Repeat("o", 2*maxCommandOutputBytes)
	sandbox.on(http.MethodPost, "/v1/sandboxes/sbx_1/executions", http.StatusOK, `{"exit_code":3,"stdout":"`+big+`","stderr":"boom"}`)
	cs := h.connect(t, h.issuer.token(t, allScopes))

	res, text := callTool(t, cs, "run_command", map[string]any{"sandbox_id": "sbx_1", "command": []any{"python", "-c", "exit(3)"}, "timeout_seconds": 600})
	if res.IsError {
		t.Fatalf("run_command: %.300s", text)
	}
	var out struct {
		ExitCode        int    `json:"exit_code"`
		Stdout          string `json:"stdout"`
		Stderr          string `json:"stderr"`
		StdoutTruncated bool   `json:"stdout_truncated"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("not JSON: %.300s", text)
	}
	if out.ExitCode != 3 || out.Stderr != "boom" || !out.StdoutTruncated || len(out.Stdout) != maxCommandOutputBytes {
		t.Errorf("exit=%d stderr=%q truncated=%v stdout=%d bytes", out.ExitCode, out.Stderr, out.StdoutTruncated, len(out.Stdout))
	}
	var body struct {
		Cmd       []string `json:"cmd"`
		TimeoutMs int64    `json:"timeout_ms"`
	}
	if err := json.Unmarshal(sandbox.last(t).Body, &body); err != nil {
		t.Fatal(err)
	}
	if strings.Join(body.Cmd, " ") != "python -c exit(3)" || body.TimeoutMs != maxCommandSeconds*1000 {
		t.Errorf("sent %+v, want the command and the timeout capped at %ds", body, maxCommandSeconds)
	}
}

func TestWriteAndReadFileUseTheSandboxPath(t *testing.T) {
	h, sandbox, _ := newSandboxHarness(t)
	sandbox.on(http.MethodPut, "/v1/sandboxes/sbx_1/files/home/user/app.py", http.StatusNoContent, "")
	sandbox.on(http.MethodGet, "/v1/sandboxes/sbx_1/files/home/user/app.py", http.StatusOK, "print('hi')\n")
	sandbox.on(http.MethodGet, "/v1/sandboxes/sbx_1/files/bin/blob", http.StatusOK, "\xff\xfe\x00")
	cs := h.connect(t, h.issuer.token(t, allScopes))

	res, text := callTool(t, cs, "write_file", map[string]any{"sandbox_id": "sbx_1", "path": "/home/user/app.py", "content": base64.StdEncoding.EncodeToString([]byte("print('hi')\n")), "encoding": "base64"})
	if res.IsError {
		t.Fatalf("write_file: %s", text)
	}
	if got := string(sandbox.last(t).Body); got != "print('hi')\n" {
		t.Errorf("the sandbox received %q", got)
	}
	res, text = callTool(t, cs, "read_file", map[string]any{"sandbox_id": "sbx_1", "path": "/home/user/app.py"})
	if res.IsError || !strings.Contains(text, `print('hi')`) || !strings.Contains(text, `"encoding":"utf8"`) {
		t.Errorf("read_file: %s", text)
	}
	res, text = callTool(t, cs, "read_file", map[string]any{"sandbox_id": "sbx_1", "path": "/bin/blob"})
	if res.IsError || !strings.Contains(text, `"encoding":"base64"`) || !strings.Contains(text, base64.StdEncoding.EncodeToString([]byte("\xff\xfe\x00"))) {
		t.Errorf("read_file of a binary: %s", text)
	}
}

func TestSandboxToolsRefuseAPathThatLeavesItsSegments(t *testing.T) {
	h, sandbox, _ := newSandboxHarness(t)
	cs := h.connect(t, h.issuer.token(t, allScopes))
	for _, args := range []map[string]any{
		{"sandbox_id": "sbx_1", "path": "/home/../etc/passwd"},
		{"sandbox_id": "../sandboxes", "path": "/x"},
		{"sandbox_id": "sbx_1", "path": "relative/x"},
	} {
		if res, text := callTool(t, cs, "read_file", args); !res.IsError {
			t.Errorf("%v was accepted: %s", args, text)
		}
	}
	if sandbox.count() != 0 {
		t.Errorf("the sandbox service was called %d times", sandbox.count())
	}
}

func TestSandboxToolsCheckTheScopes(t *testing.T) {
	h, sandbox, _ := newSandboxHarness(t)
	cs := h.connect(t, h.issuer.token(t, func(c goJWT.MapClaims) { c["scp"] = []string{"platform.read", "platform.write"} }))
	res, text := callTool(t, cs, "delete_sandbox", map[string]any{"sandbox_id": "sbx_1"})
	if !res.IsError || !strings.Contains(text, "platform.delete") {
		t.Errorf("delete_sandbox without platform.delete: isError=%v %s", res.IsError, text)
	}
	readOnly := h.connect(t, h.issuer.token(t, func(c goJWT.MapClaims) { c["scp"] = []string{"platform.read"} }))
	res, text = callTool(t, readOnly, "run_command", map[string]any{"sandbox_id": "sbx_1", "command": []any{"ls"}})
	if !res.IsError || !strings.Contains(text, "platform.write") {
		t.Errorf("run_command without platform.write: isError=%v %s", res.IsError, text)
	}
	if sandbox.count() != 0 {
		t.Errorf("the sandbox service was called %d times", sandbox.count())
	}
}

func TestSandboxToolsAreListedOnlyWhenTheServerHasASandboxService(t *testing.T) {
	without := newHarness(t)
	names := toolNames(t, without.connect(t, without.issuer.token(t, nil)))
	if names["create_sandbox"] {
		t.Error("create_sandbox is listed on a server without a sandbox service")
	}
	h, _, _ := newSandboxHarness(t)
	names = toolNames(t, h.connect(t, h.issuer.token(t, nil)))
	for _, tool := range []string{"list_sandboxes", "get_sandbox", "create_sandbox", "run_command", "read_file", "write_file", "delete_sandbox"} {
		if !names[tool] {
			t.Errorf("%s is not listed", tool)
		}
	}
}

func assertSigned(t *testing.T, call recordedCall, pub ed25519.PublicKey) {
	t.Helper()
	h := call.Header
	// LoopSandbox verifies the v1 payload only, so the sandbox client keeps signing v1.
	if v := h.Get("X-Loop-Runtime-Signature-Version"); v != "" {
		t.Errorf("sandbox call carries signature version %q; LoopSandbox reads v1 only", v)
	}
	ts, _ := strconv.ParseInt(h.Get("X-Loop-Runtime-Timestamp"), 10, 64)
	in := serviceauth.PayloadInput{UserID: h.Get("X-Loop-Runtime-User-ID"), TenantID: h.Get("X-Loop-Runtime-Tenant"), Timestamp: ts,
		Nonce: h.Get("X-Loop-Runtime-Nonce"), Method: call.Method, Path: call.Path}
	if err := serviceauth.Verify([]ed25519.PublicKey{pub}, h.Get("X-Loop-Runtime-Signature"), in); err != nil {
		t.Errorf("the signature does not verify: %v", err)
	}
}

func toolNames(t *testing.T, cs *mcp.ClientSession) map[string]bool {
	t.Helper()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tool := range res.Tools {
		names[tool.Name] = true
	}
	return names
}

// LoopSandbox accepts files and working directories only under /workspace; an agent that
// follows the schema must land there on the first try.
func TestSandboxToolsTellTheAgentFilesLiveUnderWorkspace(t *testing.T) {
	h, _, _ := newSandboxHarness(t)
	res, err := h.connect(t, h.issuer.token(t, nil)).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		switch tool.Name {
		case "read_file", "write_file", "run_command":
			raw, _ := json.Marshal(tool.InputSchema)
			if !strings.Contains(string(raw), "/workspace") {
				t.Errorf("%s does not say paths live under /workspace: %s", tool.Name, raw)
			}
			if strings.Contains(string(raw), "/home/user") {
				t.Errorf("%s still suggests /home/user, which LoopSandbox refuses", tool.Name)
			}
		}
	}
}
