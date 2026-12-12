// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/getloopscale/contracts/serviceauth"
)

// maxEngineResponseBytes caps what one engine response may bring into a tool result.
const maxEngineResponseBytes = 4 << 20

// Signer is the name the MCP server signs its API calls as (X-Loop-Runtime-Signer). The
// API trusts the server's own key for this name only (#399).
const Signer = "loop-runtime-mcp"

// Engine calls loop-runtime-api on behalf of a principal through the signed service
// path: the shared service secret, the user and team headers, and an Ed25519 signature
// (contracts/serviceauth), which the API verifies against its trust set and replay
// window. API calls are signed with payload v2 as Signer, which also covers the query,
// the client header and the body (#400).
type Engine struct {
	baseURL *url.URL
	secret  string
	key     ed25519.PrivateKey
	http    *http.Client
	// signV1 signs the v1 payload, for LoopSandbox, whose verifier reads v1 only.
	signV1 bool
}

// NewEngine returns a client for the API at baseURL. httpClient may be nil.
func NewEngine(baseURL, serviceSecret string, signingKey ed25519.PrivateKey, httpClient *http.Client) (*Engine, error) {
	u, err := url.Parse(strings.TrimSuffix(baseURL, "/"))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("engine url %q is not an absolute URL", baseURL)
	}
	if serviceSecret == "" {
		return nil, errors.New("engine: the service secret is empty")
	}
	if len(signingKey) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("engine: signing key has %d bytes, want %d", len(signingKey), ed25519.PrivateKeySize)
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}
	client := *httpClient
	client.CheckRedirect = refuseRedirect
	return &Engine{baseURL: u, secret: serviceSecret, key: signingKey, http: &client}, nil
}

// NewSandboxClient returns a client for the LoopSandbox API at baseURL, which runs with
// LOOPSANDBOX_AUTH=gateway and trusts a request signed with signingKey for the user and team
// it names, the way loop-console's sandbox gateway forwards one. It never sends the
// loop-runtime-api service secret. httpClient may be nil.
func NewSandboxClient(baseURL string, signingKey ed25519.PrivateKey, httpClient *http.Client) (*Engine, error) {
	u, err := url.Parse(strings.TrimSuffix(baseURL, "/"))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("sandbox url %q is not an absolute URL", baseURL)
	}
	if len(signingKey) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("sandbox: signing key has %d bytes, want %d", len(signingKey), ed25519.PrivateKeySize)
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}
	client := *httpClient
	client.CheckRedirect = refuseRedirect
	return &Engine{baseURL: u, key: signingKey, http: &client, signV1: true}, nil
}

// engineRequest is one call to the API. Body is sent as JSON unless RawBody is set.
type engineRequest struct {
	Method         string
	Path           string
	Query          url.Values
	Body           any
	RawBody        io.Reader
	ContentType    string
	IdempotencyKey string
}

// engineResponse is the API's answer, whatever its status.
type engineResponse struct {
	Status int
	Body   []byte
}

// enginePath joins segments under /api/v1, escaping each one, and refuses a segment that
// is empty or a dot segment.
func enginePath(segments ...string) (string, error) {
	return apiPath("/api/v1", segments...)
}

// sandboxPath builds a path of the LoopSandbox API, escaping each segment.
func sandboxPath(segments ...string) (string, error) {
	return apiPath("/v1", segments...)
}

// apiPath joins prefix and the escaped segments, refusing a segment that is empty, "." or
// "..", so no input can reach another route.
func apiPath(prefix string, segments ...string) (string, error) {
	var b strings.Builder
	b.WriteString(prefix)
	for _, s := range segments {
		if s == "" || s == "." || s == ".." {
			return "", fmt.Errorf("invalid path segment %q", s)
		}
		b.WriteByte('/')
		b.WriteString(url.PathEscape(s))
	}
	return b.String(), nil
}

// Do sends req for p. The user and team always come from p, which comes from a
// validated token; no tool input can name them.
func (e *Engine) Do(ctx context.Context, p Principal, req engineRequest) (*engineResponse, error) {
	r, err := e.newRequest(ctx, p, req)
	if err != nil {
		return nil, err
	}
	resp, err := e.http.Do(r)
	if err != nil {
		return nil, fmt.Errorf("engine: %s %s: %w", req.Method, req.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxEngineResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("engine: read %s %s: %w", req.Method, req.Path, err)
	}
	if len(raw) > maxEngineResponseBytes {
		return nil, fmt.Errorf("engine: %s %s answered more than %d bytes", req.Method, req.Path, maxEngineResponseBytes)
	}
	return &engineResponse{Status: resp.StatusCode, Body: raw}, nil
}

// Stream sends a GET for a server-sent event stream and hands the data of each event to
// onData until onData returns false, the stream ends or ctx does. A stream that does not
// end is the normal case, so ctx ending is not an error. An answer other than 200 comes
// back as the response, for the caller to report as the API phrased it.
func (e *Engine) Stream(ctx context.Context, p Principal, req engineRequest, onData func(string) bool) (*engineResponse, error) {
	req.Method = http.MethodGet
	r, err := e.newRequest(ctx, p, req)
	if err != nil {
		return nil, err
	}
	r.Header.Set("Accept", "text/event-stream")
	// The client's timeout would cut the stream; ctx bounds it instead.
	resp, err := (&http.Client{Transport: e.http.Transport, CheckRedirect: refuseRedirect}).Do(r)
	if err != nil {
		if ctx.Err() != nil {
			return &engineResponse{Status: http.StatusOK}, nil
		}
		return nil, fmt.Errorf("engine: GET %s: %w", req.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		return &engineResponse{Status: resp.StatusCode, Body: raw}, nil
	}
	reader := bufio.NewReaderSize(resp.Body, 64<<10)
	for {
		line, err := readStreamLine(reader)
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			if !onData(strings.TrimPrefix(data, " ")) {
				break
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			return nil, fmt.Errorf("engine: read GET %s: %w", req.Path, err)
		}
	}
	return &engineResponse{Status: http.StatusOK}, nil
}

// maxStreamLineBytes is the most of one event stream line Stream keeps; the rest of a longer
// line is read and dropped, so an app's log line cannot grow the server's memory.
const maxStreamLineBytes = 64 << 10

// readStreamLine reads one line without its line ending, keeping at most maxStreamLineBytes.
func readStreamLine(r *bufio.Reader) (string, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if room := maxStreamLineBytes - len(line); room > 0 {
			line = append(line, chunk[:min(len(chunk), room)]...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		return strings.TrimRight(string(line), "\r\n"), err
	}
}

// refuseRedirect keeps the client on the API: following a redirect would copy the service
// secret and the signed identity headers to wherever the Location points.
func refuseRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// newRequest builds and signs the HTTP request for req.
func (e *Engine) newRequest(ctx context.Context, p Principal, req engineRequest) (*http.Request, error) {
	if p.UserID == "" || p.TenantID == "" {
		return nil, errors.New("engine: principal without user or team")
	}
	var body io.Reader
	contentType := req.ContentType
	switch {
	case req.RawBody != nil:
		body = req.RawBody
	case req.Body != nil:
		raw, err := json.Marshal(req.Body)
		if err != nil {
			return nil, fmt.Errorf("engine: encode body: %w", err)
		}
		body = bytes.NewReader(raw)
		contentType = "application/json"
	}

	u := *e.baseURL
	// The path is already escaped segment by segment (enginePath).
	unescaped, err := url.PathUnescape(req.Path)
	if err != nil {
		return nil, fmt.Errorf("engine: path %q: %w", req.Path, err)
	}
	u.Path = e.baseURL.Path + unescaped
	u.RawPath = e.baseURL.Path + req.Path
	u.RawQuery = req.Query.Encode()

	r, err := http.NewRequestWithContext(ctx, req.Method, u.String(), body)
	if err != nil {
		return nil, fmt.Errorf("engine: build request: %w", err)
	}
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	r.Header.Set("Accept", "application/json")
	if req.IdempotencyKey != "" {
		r.Header.Set("Idempotency-Key", req.IdempotencyKey)
	}
	if err := e.sign(r, p); err != nil {
		return nil, err
	}
	return r, nil
}

func (e *Engine) sign(r *http.Request, p Principal) error {
	// The sandbox client has no secret: the shared secret belongs to loop-runtime-api alone.
	if e.secret != "" {
		r.Header.Set("X-Service-Auth", e.secret)
	}
	r.Header.Set("X-Loop-Runtime-User-ID", p.UserID)
	r.Header.Set("X-Loop-Runtime-Tenant", p.TenantID)
	if p.Email != "" {
		r.Header.Set("X-Loop-Runtime-Email", p.Email)
	}
	if p.ClientID != "" {
		r.Header.Set(serviceauth.ClientHeader, "mcp/"+p.ClientID)
	}
	if !e.signV1 {
		// After the headers above: v2 signs the client header, and the body as it is now.
		if err := serviceauth.SignRequestV2(e.key, Signer, r, p.UserID, p.TenantID, time.Now()); err != nil {
			return fmt.Errorf("engine: sign: %w", err)
		}
		return nil
	}
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		return fmt.Errorf("engine: nonce: %w", err)
	}
	nonce := base64.StdEncoding.EncodeToString(nonceBytes)
	ts := time.Now().Unix()
	sig, err := serviceauth.Sign(e.key, serviceauth.PayloadInput{
		UserID: p.UserID, TenantID: p.TenantID, Timestamp: ts,
		Nonce: nonce, Method: r.Method, Path: r.URL.Path,
	})
	if err != nil {
		return fmt.Errorf("engine: sign: %w", err)
	}
	r.Header.Set(serviceauth.SignatureHeader, sig)
	r.Header.Set(serviceauth.TimestampHeader, strconv.FormatInt(ts, 10))
	r.Header.Set(serviceauth.NonceHeader, nonce)
	return nil
}
