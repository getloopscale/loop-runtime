// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Command loop-runtime-mcp serves the platform MCP server (#390). It ships in the
// loop-runtime-api image and runs as its own Deployment behind agentgateway.
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/mcpserver"
)

// config is read from the environment only, so the chart owns every value.
type config struct {
	Addr                string
	Issuer              string
	JWKSURL             string
	Resource            string
	ResourceMetadataURL string
	EngineURL           string
	SandboxURL          string
	ServiceSecret       string
	SigningKey          ed25519.PrivateKey
}

func loadConfig(getenv func(string) string) (config, error) {
	c := config{
		Addr:                getenv("LOOP_RUNTIME_MCP_ADDR"),
		Issuer:              getenv("LOOP_RUNTIME_MCP_ISSUER"),
		JWKSURL:             getenv("LOOP_RUNTIME_MCP_JWKS_URL"),
		Resource:            getenv("LOOP_RUNTIME_MCP_RESOURCE"),
		ResourceMetadataURL: getenv("LOOP_RUNTIME_MCP_RESOURCE_METADATA_URL"),
		EngineURL:           getenv("LOOP_RUNTIME_MCP_ENGINE_URL"),
		SandboxURL:          strings.TrimSpace(getenv("LOOP_RUNTIME_MCP_SANDBOX_URL")),
		ServiceSecret:       getenv("LOOP_RUNTIME_SERVICE_AUTH_SECRET"),
	}
	if c.Addr == "" {
		c.Addr = ":8080"
	}
	var missing []string
	for name, v := range map[string]string{
		"LOOP_RUNTIME_MCP_ISSUER":                       c.Issuer,
		"LOOP_RUNTIME_MCP_JWKS_URL":                     c.JWKSURL,
		"LOOP_RUNTIME_MCP_RESOURCE":                     c.Resource,
		"LOOP_RUNTIME_MCP_RESOURCE_METADATA_URL":        c.ResourceMetadataURL,
		"LOOP_RUNTIME_MCP_ENGINE_URL":                   c.EngineURL,
		"LOOP_RUNTIME_SERVICE_AUTH_SECRET":              c.ServiceSecret,
		"LOOP_RUNTIME_SERVICE_AUTH_ED25519_PRIVATE_KEY": getenv("LOOP_RUNTIME_SERVICE_AUTH_ED25519_PRIVATE_KEY"),
	} {
		if strings.TrimSpace(v) == "" {
			missing = append(missing, name)
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		return config{}, fmt.Errorf("missing environment: %s", strings.Join(missing, ", "))
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(getenv("LOOP_RUNTIME_SERVICE_AUTH_ED25519_PRIVATE_KEY")))
	if err != nil {
		return config{}, fmt.Errorf("LOOP_RUNTIME_SERVICE_AUTH_ED25519_PRIVATE_KEY is not base64: %w", err)
	}
	if len(raw) != ed25519.PrivateKeySize {
		return config{}, fmt.Errorf("LOOP_RUNTIME_SERVICE_AUTH_ED25519_PRIVATE_KEY has %d bytes, want %d", len(raw), ed25519.PrivateKeySize)
	}
	c.SigningKey = ed25519.PrivateKey(raw)
	return c, nil
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("loop-runtime-mcp stopped", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	c, err := loadConfig(os.Getenv)
	if err != nil {
		return err
	}
	engine, err := mcpserver.NewEngine(c.EngineURL, c.ServiceSecret, c.SigningKey, nil)
	if err != nil {
		return err
	}
	var sandboxes *mcpserver.Engine
	if c.SandboxURL != "" {
		if sandboxes, err = mcpserver.NewSandboxClient(c.SandboxURL, c.SigningKey, nil); err != nil {
			return err
		}
	}
	handler, err := mcpserver.NewHandler(mcpserver.Config{
		Verifier:            mcpserver.NewTokenVerifier(c.JWKSURL, c.Issuer, c.Resource),
		Engine:              engine,
		Sandboxes:           sandboxes,
		ResourceMetadataURL: c.ResourceMetadataURL,
		Version:             "1",
		Logger:              logger,
	})
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: c.Addr, Handler: handler, ReadHeaderTimeout: 10 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	logger.Info("loop-runtime-mcp listening", "addr", c.Addr, "resource", c.Resource, "issuer", c.Issuer)
	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
}
