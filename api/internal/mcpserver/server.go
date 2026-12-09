// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mcpserver

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Config wires the server to Hydra and to loop-runtime-api.
type Config struct {
	Verifier *TokenVerifier
	Engine   *Engine
	// Sandboxes is the LoopSandbox API. Nil leaves the sandbox tools out.
	Sandboxes *Engine
	// ResourceMetadataURL is the public protected-resource metadata document (RFC 9728)
	// named in every 401, so a client that lacks a token knows where to sign in.
	ResourceMetadataURL string
	Version             string
	Logger              *slog.Logger
}

// NewHandler serves MCP at /mcp and a liveness probe at /healthz. Every /mcp request
// carries a bearer token the server validates itself; the scopes each tool needs are
// checked when the tool runs, so tools/list works for any valid token.
func NewHandler(cfg Config) (http.Handler, error) {
	if cfg.Verifier == nil || cfg.Engine == nil {
		return nil, errors.New("mcpserver: verifier and engine are required")
	}
	if cfg.ResourceMetadataURL == "" {
		return nil, errors.New("mcpserver: the resource metadata URL is required")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	server := newServer(cfg)
	// Stateless: any replica answers any request, so the Deployment scales and rolls
	// without sticky sessions. The tools need no server-to-client requests.
	streamable := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		Logger:       cfg.Logger,
	})
	protected := auth.RequireBearerToken(cfg.Verifier.Verify, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: cfg.ResourceMetadataURL,
	})(streamable)

	mux := http.NewServeMux()
	mux.Handle("/mcp", protected)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	})
	return mux, nil
}

func newServer(cfg Config) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "loopscale", Title: "LoopScale", Version: cfg.Version}, &mcp.ServerOptions{
		Instructions: serverInstructions,
		Logger:       cfg.Logger,
	})
	registerTools(s, cfg.Engine)
	if cfg.Sandboxes != nil {
		registerSandboxTools(s, cfg.Sandboxes)
	}
	return s
}

const serverInstructions = `Operates the LoopScale platform for the signed-in user, inside the team they chose when they approved access. Call whoami first to learn the user, the team and the granted scopes. Tools marked destructive delete or replace live resources: confirm with the user before calling them.`
