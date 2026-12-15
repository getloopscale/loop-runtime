// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// runPlatformSeed runs seed-aws-platform-secret.sh against the fake aws of h.
func runPlatformSeed(t *testing.T, h *issuedKeysHarness) {
	t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "helmfile", "scripts", "seed-aws-platform-secret.sh"), "loop-runtime/staging/platform")
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(h.dir, "bin")+":"+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("seed: %v\n%s", err, out)
	}
}

// signingKeyPair decodes a private key the way Go's crypto/ed25519 reads it and checks
// that the stored public key is its public half.
func signingKeyPair(t *testing.T, secret map[string]string, private, public string) ed25519.PublicKey {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(secret[private])
	if err != nil || len(raw) != ed25519.PrivateKeySize {
		t.Fatalf("%s is not a base64 Ed25519 private key (%d bytes, %v)", private, len(raw), err)
	}
	pub := ed25519.PrivateKey(raw).Public().(ed25519.PublicKey)
	if secret[public] != base64.StdEncoding.EncodeToString(pub) {
		t.Fatalf("%s is not the public half of %s", public, private)
	}
	return pub
}

// The platform MCP server signs with a key pair of its own (#399), which the seed makes
// next to loop-console's, so the API can tell the two services apart.
func TestTheSeedMakesTheMCPServerASigningKeyOfItsOwn(t *testing.T) {
	h := newIssuedKeysHarness(t, `{}`)
	runPlatformSeed(t, h)
	secret := h.secret()
	console := signingKeyPair(t, secret, "service-auth-ed25519-private-key", "service-auth-ed25519-public-key")
	mcp := signingKeyPair(t, secret, "service-auth-mcp-ed25519-private-key", "service-auth-mcp-ed25519-public-key")
	if console.Equal(mcp) {
		t.Fatal("the MCP server got loop-console's key")
	}

	// A second run keeps both keys.
	runPlatformSeed(t, h)
	again := h.secret()
	for _, k := range []string{"service-auth-ed25519-private-key", "service-auth-mcp-ed25519-private-key"} {
		if again[k] != secret[k] {
			t.Errorf("%s changed on a second run", k)
		}
	}
}

// LoopSandbox reads its snapshot key and its secrets key as 64 hexadecimal characters, 32
// bytes, and refuses to start with anything else.
func TestTheSeedMakesLoopSandboxKeysItsAPIAccepts(t *testing.T) {
	h := newIssuedKeysHarness(t, `{}`)
	runPlatformSeed(t, h)
	secret := h.secret()
	for _, k := range []string{"loopsandbox-db-password", "loopsandbox-snapshot-key", "loopsandbox-secrets-key"} {
		if raw, err := hex.DecodeString(secret[k]); err != nil || len(raw) != 32 {
			t.Errorf("%s is not 32 bytes in hexadecimal (%d bytes, %v)", k, len(raw), err)
		}
	}
	if secret["loopsandbox-snapshot-key"] == secret["loopsandbox-secrets-key"] {
		t.Error("the snapshot key and the secrets key are the same")
	}
}
