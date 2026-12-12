// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mcpserver

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	"github.com/getloopscale/contracts/serviceauth"
)

// recordedCall is one request the fake engine received.
type recordedCall struct {
	Method, Path, RawQuery string
	Header                 http.Header
	Body                   []byte
}

// fakeEngine stands in for loop-runtime-api: it records each call and answers with the
// status and body registered for "METHOD /path".
type fakeEngine struct {
	mu        sync.Mutex
	calls     []recordedCall
	responses map[string]fakeResponse
	srv       *httptest.Server
}

type fakeResponse struct {
	status      int
	body        string
	contentType string
	// hold keeps the connection open after the body until the caller goes away, as a
	// server-sent event stream does.
	hold bool
}

func newFakeEngine(t *testing.T) *fakeEngine {
	t.Helper()
	f := &fakeEngine{responses: map[string]fakeResponse{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.calls = append(f.calls, recordedCall{Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery, Header: r.Header.Clone(), Body: body})
		resp, ok := f.responses[r.Method+" "+r.URL.Path]
		f.mu.Unlock()
		if !ok {
			resp = fakeResponse{status: http.StatusNotFound, body: `{"error":{"code":"NOT_FOUND","message":"no such route in the fake"}}`}
		}
		contentType := resp.contentType
		if contentType == "" {
			contentType = "application/json"
		}
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(resp.status)
		_, _ = w.Write([]byte(resp.body))
		if resp.hold {
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-r.Context().Done()
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeEngine) on(method, path string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.responses[method+" "+path] = fakeResponse{status: status, body: body}
}

// onStream answers "METHOD /path" with a server-sent event stream that stays open.
func (f *fakeEngine) onStream(method, path, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.responses[method+" "+path] = fakeResponse{status: http.StatusOK, body: body, contentType: "text/event-stream", hold: true}
}

// all returns every call received so far, in order.
func (f *fakeEngine) all() []recordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedCall(nil), f.calls...)
}

func (f *fakeEngine) last(t *testing.T) recordedCall {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		t.Fatal("the engine received no call")
	}
	return f.calls[len(f.calls)-1]
}

func (f *fakeEngine) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func newTestEngine(t *testing.T, f *fakeEngine) (*Engine, ed25519.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewEngine(f.srv.URL, "service-secret", priv, nil)
	if err != nil {
		t.Fatal(err)
	}
	return e, pub
}

var testPrincipal = Principal{UserID: "user-1", TenantID: "tn-1", Email: "user@example.test", ClientID: "dcr-client-1", Scopes: []string{"platform.read"}}

func TestEngineCallsCarryTheSignedIdentityOfTheToken(t *testing.T) {
	f := newFakeEngine(t)
	f.on(http.MethodPost, "/api/v1/projects/web/scale", http.StatusOK, `{"replicas":2}`)
	e, pub := newTestEngine(t, f)

	resp, err := e.Do(context.Background(), testPrincipal, engineRequest{Method: http.MethodPost, Path: "/api/v1/projects/web/scale", Body: map[string]int{"replicas": 2}, IdempotencyKey: "key-1"})
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if resp.Status != http.StatusOK || string(resp.Body) != `{"replicas":2}` {
		t.Errorf("response = %d %s", resp.Status, resp.Body)
	}

	call := f.last(t)
	h := call.Header
	for header, want := range map[string]string{
		"X-Service-Auth":         "service-secret",
		"X-Loop-Runtime-User-ID": "user-1",
		"X-Loop-Runtime-Tenant":  "tn-1",
		"X-Loop-Runtime-Email":   "user@example.test",
		"X-Loop-Runtime-Client":  "mcp/dcr-client-1",
		"Idempotency-Key":        "key-1",
		"Content-Type":           "application/json",
	} {
		if got := h.Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	if h.Get("Authorization") != "" {
		t.Error("the engine call carries an Authorization header; the user's token must never be forwarded")
	}
	// v2 under the MCP server's own signer name, so the API checks its own key and the
	// signature covers the client header and the body (#399, #400).
	if h.Get("X-Loop-Runtime-Signature-Version") != "2" || h.Get("X-Loop-Runtime-Signer") != "loop-runtime-mcp" {
		t.Fatalf("signature version %q, signer %q; want 2 and loop-runtime-mcp",
			h.Get("X-Loop-Runtime-Signature-Version"), h.Get("X-Loop-Runtime-Signer"))
	}
	ts, _ := strconv.ParseInt(h.Get("X-Loop-Runtime-Timestamp"), 10, 64)
	digest := sha256.Sum256(call.Body)
	in := serviceauth.PayloadInputV2{
		Signer: "loop-runtime-mcp", UserID: "user-1", TenantID: "tn-1", Timestamp: ts,
		Nonce: h.Get("X-Loop-Runtime-Nonce"), Method: http.MethodPost, Path: "/api/v1/projects/web/scale",
		Client: "mcp/dcr-client-1", BodyDigest: hex.EncodeToString(digest[:]), BodyLength: int64(len(call.Body)),
	}
	if err := serviceauth.VerifyV2([]ed25519.PublicKey{pub}, h.Get("X-Loop-Runtime-Signature"), in); err != nil {
		t.Errorf("the API's verifier refuses the signature: %v", err)
	}
	var body map[string]int
	if err := json.Unmarshal(call.Body, &body); err != nil || body["replicas"] != 2 {
		t.Errorf("body = %s", call.Body)
	}
}

func TestEngineRefusesAPrincipalWithoutUserOrTeam(t *testing.T) {
	f := newFakeEngine(t)
	e, _ := newTestEngine(t, f)

	for _, p := range []Principal{{TenantID: "tn-1"}, {UserID: "user-1"}} {
		if _, err := e.Do(context.Background(), p, engineRequest{Method: http.MethodGet, Path: "/api/v1/projects"}); err == nil {
			t.Errorf("Do accepted principal %+v", p)
		}
	}
	if f.count() != 0 {
		t.Errorf("the engine was called %d times", f.count())
	}
}

// A name from the model goes into the path as one segment: it cannot add segments or
// climb out of the route it was meant for.
func TestEnginePathsEscapeTheirSegments(t *testing.T) {
	got, err := enginePath("projects", "a/b c", "environments", "prod")
	if err != nil || got != "/api/v1/projects/a%2Fb%20c/environments/prod" {
		t.Errorf("enginePath = %q, %v", got, err)
	}
	for _, bad := range []string{"", ".", ".."} {
		if _, err := enginePath("projects", bad); err == nil {
			t.Errorf("enginePath accepted segment %q", bad)
		}
	}
}
