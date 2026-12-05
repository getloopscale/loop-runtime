// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package artifactshttp

import (
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/getloopscale/loop-runtime/api/internal/artifacts"
)

// ContentRoute is the content host's one route: the token, then the path of a
// file inside the artifact. The page is index.html, at the token's root.
const ContentRoute = "/c/{token}/*"

// contentCSP lets the page run its own scripts and the libraries it loads from
// the public CDNs, and fetch only from its own host. The sandbox without
// allow-same-origin gives it an opaque origin: it reads no cookie and no
// storage of the content host, and it can never act as the console.
const contentCSP = "sandbox allow-scripts allow-popups allow-popups-to-escape-sandbox allow-forms allow-downloads allow-modals; " +
	"default-src 'self' data: blob: https://cdnjs.cloudflare.com https://cdn.jsdelivr.net https://unpkg.com; " +
	"script-src 'self' 'unsafe-inline' 'unsafe-eval' blob: https://cdnjs.cloudflare.com https://cdn.jsdelivr.net https://unpkg.com; " +
	"style-src 'self' 'unsafe-inline' https://cdnjs.cloudflare.com https://cdn.jsdelivr.net https://unpkg.com https://fonts.googleapis.com; " +
	"font-src 'self' data: https://fonts.gstatic.com https://cdnjs.cloudflare.com https://cdn.jsdelivr.net; " +
	"img-src 'self' data: blob:; " +
	"connect-src 'self'; " +
	"form-action 'none'; base-uri 'none'"

// ContentDeps are what the content host needs.
type ContentDeps struct {
	Blobs      artifacts.Blobs
	Bucket     string
	ContentKey []byte
	// ContentHost is the only host the content is served on; any other host
	// answers 404, so an artifact never runs on the API's or the console's host.
	ContentHost string
	// FrameAncestors are the origins allowed to frame an artifact: the console.
	FrameAncestors string
}

// ContentHandler serves the files of an artifact version to whoever holds a
// content token for it.
type ContentHandler struct {
	deps ContentDeps
	now  func() time.Time
}

// NewContentHandler builds the content handler.
func NewContentHandler(deps ContentDeps) *ContentHandler {
	return &ContentHandler{deps: deps, now: time.Now}
}

// Serve handles GET /c/{token}/{path} on the content host.
func (h *ContentHandler) Serve(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(hostOnly(r.Host), h.deps.ContentHost) {
		http.NotFound(w, r)
		return
	}
	ref, err := artifacts.VerifyContentToken(h.deps.ContentKey, chi.URLParam(r, "token"), h.now())
	if err != nil {
		http.NotFound(w, r)
		return
	}
	filePath := chi.URLParam(r, "*")
	if filePath == "" {
		filePath = artifacts.IndexFile
	}
	// The raw path is checked as well: a client that sends %2e%2e expects it to
	// stay a literal segment, and it must not be decoded into a traversal.
	if strings.Contains(strings.ToLower(r.URL.RawPath), "%2e") || strings.Contains(strings.ToLower(r.URL.RawPath), "%2f") {
		http.NotFound(w, r)
		return
	}
	if _, err := artifacts.CleanFilePath(filePath); err != nil {
		http.NotFound(w, r)
		return
	}
	body, err := h.deps.Blobs.Open(r.Context(), h.deps.Bucket, artifacts.ObjectKey(ref, filePath))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() { _ = body.Close() }()

	hdr := w.Header()
	hdr.Del("X-Frame-Options")
	csp := contentCSP + "; frame-ancestors " + h.frameAncestors()
	hdr.Set("Content-Security-Policy", csp)
	hdr.Set("Content-Type", artifacts.ContentType(filePath))
	hdr.Set("X-Content-Type-Options", "nosniff")
	hdr.Set("X-Robots-Tag", "noindex, nofollow")
	// The token is in the URL: it must not leave in a Referer header.
	hdr.Set("Referrer-Policy", "no-referrer")
	// A sandboxed page has the opaque origin "null"; its fetches of its own
	// data files are cross-origin and need this to be readable.
	hdr.Set("Access-Control-Allow-Origin", "*")
	hdr.Set("Cross-Origin-Resource-Policy", "cross-origin")
	hdr.Set("Cache-Control", "private, max-age=300")
	if _, err := io.Copy(w, body); err != nil {
		slog.Warn("artifacts: content copy stopped", "error", err, "artifact_id", ref.ArtifactID, "path", filePath)
	}
}

func (h *ContentHandler) frameAncestors() string {
	if strings.TrimSpace(h.deps.FrameAncestors) == "" {
		return "'none'"
	}
	return h.deps.FrameAncestors
}

func hostOnly(hostport string) string {
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		return host
	}
	return hostport
}
