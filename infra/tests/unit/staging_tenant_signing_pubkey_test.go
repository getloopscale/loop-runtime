// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeSigningKubectl answers `get secret` on the build context with a key pair Secret whose
// cosign.pub is $FAKE_PUB (base64), and records every other call with its stdin. The script
// pipes `create` into `apply`, so two calls run at once: each is recorded as one line, its
// newlines escaped, in a single append, or the lines of a multi-line argument interleave.
const fakeSigningKubectl = `#!/usr/bin/env bash
set -euo pipefail
call="$*"
printf '%s\n' "${call//$'\n'/\\n}" >>"$FAKE_STATE/calls"
case "$*" in
  *"get secret cosign-signing-key"*) printf '%s' "$FAKE_PUB" ;;
  *"apply -f -"*) cat >>"$FAKE_STATE/applied" ;;
  *"--dry-run=client"*) echo "dry-run: $*" ;;
esac
`

func runTenantSigningPubkey(t *testing.T, pub string, args ...string) (state, stderr string, err error) {
	t.Helper()
	bin, state := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(fakeSigningKubectl), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{filepath.Join(repoRoot(), "infra", "staging", "tenant-signing-pubkey.sh")}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "FAKE_STATE="+state, "FAKE_PUB="+pub)
	var errOut strings.Builder
	cmd.Stderr = &errOut
	err = cmd.Run()
	return state, errOut.String(), err
}

// #56: each cell gets the public half of the build's signing key, and nothing else.
func TestTenantSigningPubkeyCopiesOnlyThePublicKeyToEachCell(t *testing.T) {
	pem := "-----BEGIN PUBLIC KEY-----\nMFkw\n-----END PUBLIC KEY-----"
	state, stderr, err := runTenantSigningPubkey(t, b64(pem), "cell-0", "cell-1")
	if err != nil {
		t.Fatalf("tenant-signing-pubkey.sh: %v\n%s", err, stderr)
	}
	calls, _ := os.ReadFile(filepath.Join(state, "calls"))
	for _, cell := range []string{"cell-0", "cell-1"} {
		want := "--context " + cell + " -n cosign-system create secret generic tenant-signing-pubkey --from-literal=cosign.pub=" +
			strings.ReplaceAll(pem, "\n", `\n`)
		if !strings.Contains(string(calls), want) {
			t.Errorf("no Secret written to %s:\n%s", cell, calls)
		}
	}
	if strings.Contains(string(calls), "cosign.key") || strings.Contains(string(calls), "cosign.password") {
		t.Errorf("the private key or its password was asked for:\n%s", calls)
	}
}

func TestTenantSigningPubkeyRefusesWhatIsNotAPublicKey(t *testing.T) {
	_, stderr, err := runTenantSigningPubkey(t, b64("-----BEGIN ENCRYPTED SIGSTORE PRIVATE KEY-----"), "cell-0")
	if err == nil || !strings.Contains(stderr, "not a PEM public key") {
		t.Errorf("err = %v, stderr = %q; want a refusal", err, stderr)
	}
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// The build sync writes argo/cosign-signing-key and the cell sync installs the policy that
// reads the copy, so the copy runs between the two, with every deploy and rebuild.
func TestStagingPlatformCopiesTheSigningPubkeyBeforeTheCellsSync(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	taskfile := string(raw)
	build := strings.Index(taskfile, "-f infra/helmfile/build.helmfile.yaml.gotmpl -e staging")
	copyKey := strings.Index(taskfile, "infra/staging/tenant-signing-pubkey.sh cell-0 cell-1")
	cells := strings.Index(taskfile, "-f infra/helmfile/cell.helmfile.yaml.gotmpl -e staging")
	if copyKey < 0 {
		t.Fatal("taskfiles/staging.yml never runs infra/staging/tenant-signing-pubkey.sh for both cells")
	}
	if build < 0 || cells < 0 || !(build < copyKey && copyKey < cells) {
		t.Errorf("the key is copied at %d, want between the build sync (%d) and the cells sync (%d)", copyKey, build, cells)
	}
}
