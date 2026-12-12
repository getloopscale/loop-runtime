// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"testing"
)

// The platform MCP server signs with a key of its own (#399), which the API reads from
// its own pair of variables and trusts for the signer loop-runtime-mcp only.
func TestTheMCPServersKeysAreTrustedForItsSignerName(t *testing.T) {
	cur, _, _ := ed25519.GenerateKey(rand.Reader)
	prev, _, _ := ed25519.GenerateKey(rand.Reader)
	t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_MCP_ED25519_PUBLIC_CURRENT", base64.StdEncoding.EncodeToString(cur))
	t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_MCP_ED25519_PUBLIC_PREVIOUS", base64.StdEncoding.EncodeToString(prev))

	signers, err := loadServiceAuthSignerKeysE()
	if err != nil {
		t.Fatalf("loadServiceAuthSignerKeysE: %v", err)
	}
	keys := signers["loop-runtime-mcp"]
	if len(keys) != 2 || !keys[0].Equal(cur) || !keys[1].Equal(prev) {
		t.Fatalf("loop-runtime-mcp keys = %v, want current then previous", keys)
	}
	if _, ok := signers["loop-console"]; ok {
		t.Error("loop-console's keys come from LOOP_RUNTIME_SERVICE_AUTH_ED25519_PUBLIC_*, not from the signer map")
	}
}

func TestWithoutMCPKeysTheMCPSignerIsNotTrusted(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_MCP_ED25519_PUBLIC_CURRENT", "")
	t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_MCP_ED25519_PUBLIC_PREVIOUS", "")
	signers, err := loadServiceAuthSignerKeysE()
	if err != nil {
		t.Fatalf("loadServiceAuthSignerKeysE: %v", err)
	}
	if _, ok := signers["loop-runtime-mcp"]; ok {
		t.Fatal("an unset key must leave loop-runtime-mcp out, so its signatures are refused as unknown")
	}
}

// A malformed key stops the boot rather than leave the service untrusted (RFC Q5).
func TestAMalformedMCPKeyFailsTheBoot(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_MCP_ED25519_PUBLIC_CURRENT", "not-base64!")
	if _, err := loadServiceAuthSignerKeysE(); err == nil {
		t.Fatal("a malformed key must be an error")
	}
}

func TestRequireSignatureV2DefaultsToFalse(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_REQUIRE_SIGNATURE_V2", "")
	if serviceAuthRequireSignatureV2() {
		t.Fatal("unset must keep accepting v1")
	}
	for _, v := range []string{"true", "1", "YES"} {
		t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_REQUIRE_SIGNATURE_V2", v)
		if !serviceAuthRequireSignatureV2() {
			t.Errorf("%q must require v2", v)
		}
	}
}
