// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mcpserver

import (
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

// Engine calls loop-runtime-api on behalf of a principal through the signed service
// path: the shared service secret, the user and team headers, and an Ed25519 signature
// over method, path, user, team, timestamp and nonce (contracts/serviceauth), which the
// API verifies against its trust set and replay window.
type Engine struct {
	baseURL *url.URL
	secret  string
	key     ed25519.PrivateKey
	http    *http.Client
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
	return &Engine{baseURL: u, secret: serviceSecret, key: signingKey, http: httpClient}, nil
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
	var b strings.Builder
	b.WriteString("/api/v1")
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

func (e *Engine) sign(r *http.Request, p Principal) error {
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
	r.Header.Set("X-Service-Auth", e.secret)
	r.Header.Set("X-Loop-Runtime-User-ID", p.UserID)
	r.Header.Set("X-Loop-Runtime-Tenant", p.TenantID)
	if p.Email != "" {
		r.Header.Set("X-Loop-Runtime-Email", p.Email)
	}
	if p.ClientID != "" {
		r.Header.Set("X-Loop-Runtime-Client", "mcp/"+p.ClientID)
	}
	r.Header.Set("X-Loop-Runtime-Signature", sig)
	r.Header.Set("X-Loop-Runtime-Timestamp", strconv.FormatInt(ts, 10))
	r.Header.Set("X-Loop-Runtime-Nonce", nonce)
	return nil
}
