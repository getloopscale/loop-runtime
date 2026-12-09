// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
)

func validEnv(t *testing.T) map[string]string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"LOOP_RUNTIME_MCP_ISSUER":                       "https://auth.example.test/",
		"LOOP_RUNTIME_MCP_JWKS_URL":                     "http://hydra:4444/.well-known/jwks.json",
		"LOOP_RUNTIME_MCP_RESOURCE":                     "https://mcp.example.test/mcp",
		"LOOP_RUNTIME_MCP_RESOURCE_METADATA_URL":        "https://mcp.example.test/.well-known/oauth-protected-resource/mcp",
		"LOOP_RUNTIME_MCP_ENGINE_URL":                   "http://loop-runtime-api:3001",
		"LOOP_RUNTIME_SERVICE_AUTH_SECRET":              "secret",
		"LOOP_RUNTIME_SERVICE_AUTH_ED25519_PRIVATE_KEY": base64.StdEncoding.EncodeToString(priv),
	}
}

func TestTheServerStartsFromACompleteEnvironment(t *testing.T) {
	env := validEnv(t)
	c, err := loadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if c.Addr != ":8080" || len(c.SigningKey) != ed25519.PrivateKeySize || c.Resource != "https://mcp.example.test/mcp" {
		t.Errorf("config = %+v", c)
	}
}

// A missing value stops the process at start, naming every variable that is missing,
// instead of serving tools that fail on the first call.
func TestTheServerRefusesToStartWithoutItsConfiguration(t *testing.T) {
	env := validEnv(t)
	delete(env, "LOOP_RUNTIME_MCP_RESOURCE")
	delete(env, "LOOP_RUNTIME_SERVICE_AUTH_SECRET")
	_, err := loadConfig(func(k string) string { return env[k] })
	if err == nil || !strings.Contains(err.Error(), "LOOP_RUNTIME_MCP_RESOURCE, LOOP_RUNTIME_SERVICE_AUTH_SECRET") {
		t.Errorf("err = %v", err)
	}

	env = validEnv(t)
	env["LOOP_RUNTIME_SERVICE_AUTH_ED25519_PRIVATE_KEY"] = base64.StdEncoding.EncodeToString([]byte("short"))
	if _, err := loadConfig(func(k string) string { return env[k] }); err == nil || !strings.Contains(err.Error(), "has 5 bytes") {
		t.Errorf("short key err = %v", err)
	}
}
