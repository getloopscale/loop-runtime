// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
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

// Argo CD's argocd-secret comes from the platform secret (#1002): its server key, and the
// admin password with the bcrypt hash Argo CD reads, made once and kept as a pair.
func TestTheSeedMakesArgoCDsSecretKeysAndAMatchingAdminHash(t *testing.T) {
	h := newIssuedKeysHarness(t, `{}`)
	runPlatformSeed(t, h)
	secret := h.secret()
	for _, k := range []string{"argocd-server-secretkey", "argocd-admin-password"} {
		if raw, err := hex.DecodeString(secret[k]); err != nil || len(raw) != 32 {
			t.Errorf("%s is not 32 bytes in hexadecimal (%d bytes, %v)", k, len(raw), err)
		}
	}
	if err := bcrypt.CompareHashAndPassword([]byte(secret["argocd-admin-password-bcrypt"]), []byte(secret["argocd-admin-password"])); err != nil {
		t.Fatalf("argocd-admin-password-bcrypt is not a hash of argocd-admin-password: %v", err)
	}
	if _, err := time.Parse(time.RFC3339, secret["argocd-admin-password-mtime"]); err != nil {
		t.Errorf("argocd-admin-password-mtime %q is not an RFC 3339 time: %v", secret["argocd-admin-password-mtime"], err)
	}

	// A second run keeps all four.
	runPlatformSeed(t, h)
	again := h.secret()
	for _, k := range []string{"argocd-server-secretkey", "argocd-admin-password", "argocd-admin-password-bcrypt", "argocd-admin-password-mtime"} {
		if again[k] != secret[k] {
			t.Errorf("%s changed on a second run", k)
		}
	}
}

// An operator who rotates the admin password gets a new hash on the next run.
func TestTheSeedRehashesARotatedArgoCDAdminPassword(t *testing.T) {
	h := newIssuedKeysHarness(t, `{}`)
	runPlatformSeed(t, h)
	secret := h.secret()
	secret["argocd-admin-password"] = "rotated-by-an-operator"
	h.writeSecret(secret)
	runPlatformSeed(t, h)
	again := h.secret()
	if err := bcrypt.CompareHashAndPassword([]byte(again["argocd-admin-password-bcrypt"]), []byte("rotated-by-an-operator")); err != nil {
		t.Fatalf("the hash does not follow the rotated password: %v", err)
	}
	if again["argocd-admin-password-mtime"] == secret["argocd-admin-password-mtime"] && again["argocd-admin-password-bcrypt"] == secret["argocd-admin-password-bcrypt"] {
		t.Error("nothing changed after a rotation")
	}
}

// writeSecret replaces what the fake Secrets Manager holds, as an operator's edit would.
func (h *issuedKeysHarness) writeSecret(doc map[string]string) {
	h.t.Helper()
	data, err := json.Marshal(doc)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dir, "secret.json"), data, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// The operator secret of loop-runtime-api's admin routes, which the validation run pins one
// tenant per cell with (#1002): 32 random bytes in hexadecimal, made once.
func TestTheSeedMakesTheAPIAdminServiceSecretOnce(t *testing.T) {
	h := newIssuedKeysHarness(t, `{}`)
	runPlatformSeed(t, h)
	secret := h.secret()
	const key = "api-admin-service-auth-secret"
	if raw, err := hex.DecodeString(secret[key]); err != nil || len(raw) != 32 {
		t.Fatalf("%s is not 32 bytes in hexadecimal (%d bytes, %v)", key, len(raw), err)
	}
	if secret[key] == secret["service-auth-secret"] {
		t.Error("the admin secret is the service-auth secret loop-console holds")
	}
	runPlatformSeed(t, h)
	if again := h.secret(); again[key] != secret[key] {
		t.Errorf("%s changed on a second run", key)
	}
}
