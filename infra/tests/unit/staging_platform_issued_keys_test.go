// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// infra/staging/platform-issued-keys.sh: the keys of the platform secret that a third party
// issues survive a rebuild.
//
// seed-aws-platform-secret.sh can only write a placeholder for a key such as OpenAI's. A
// rebuild empties the emulator's Secrets Manager, so the real key an operator put in the
// secret was replaced by the placeholder every night. The host keeps those keys in one
// JSON file and this script writes them into the platform secret after the seed.

package unit

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// issuedKeysHarness runs platform-issued-keys.sh with an `aws` that serves <dir>/secret.json
// as the secret string and stores what put-secret-value sends in the same file, counting
// the writes in <dir>/puts.
type issuedKeysHarness struct {
	t    *testing.T
	dir  string
	file string
}

func newIssuedKeysHarness(t *testing.T, secret string) *issuedKeysHarness {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "secret.json"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := `#!/usr/bin/env bash
set -euo pipefail
[[ "$1 $2" == "secretsmanager get-secret-value" || "$1 $2" == "secretsmanager put-secret-value" ]] || { echo "unexpected aws $*" >&2; exit 1; }
[[ "$*" == *"--secret-id loop-runtime/staging/platform"* ]] || { echo "wrong secret: $*" >&2; exit 1; }
if [[ "$2" == get-secret-value ]]; then
  cat "` + dir + `/secret.json"
else
  while [[ $# -gt 0 ]]; do
    if [[ "$1" == --secret-string ]]; then
      [[ "$2" == file://* ]] || { echo "secret passed on the command line" >&2; exit 1; }
      cp "${2#file://}" "` + dir + `/secret.json"
    fi
    shift
  done
  echo x >>"` + dir + `/puts"
fi
`
	if err := os.WriteFile(filepath.Join(bin, "aws"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	return &issuedKeysHarness{t: t, dir: dir, file: filepath.Join(dir, "platform-issued-keys.json")}
}

func (h *issuedKeysHarness) run() (string, error) {
	h.t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "staging", "platform-issued-keys.sh"), "loop-runtime/staging/platform")
	cmd.Env = append(os.Environ(),
		"PATH="+filepath.Join(h.dir, "bin")+":"+os.Getenv("PATH"),
		"PLATFORM_ISSUED_KEYS_FILE="+h.file,
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (h *issuedKeysHarness) secret() map[string]string {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(h.dir, "secret.json"))
	if err != nil {
		h.t.Fatal(err)
	}
	doc := map[string]string{}
	if err := json.Unmarshal(data, &doc); err != nil {
		h.t.Fatalf("the secret is not a JSON object: %v", err)
	}
	return doc
}

func (h *issuedKeysHarness) puts() int {
	data, err := os.ReadFile(filepath.Join(h.dir, "puts"))
	if err != nil {
		return 0
	}
	return strings.Count(string(data), "x")
}

func TestPlatformIssuedKeysReplaceThePlaceholders(t *testing.T) {
	h := newIssuedKeysHarness(t, `{"data-plane-openai-api-key": "sk-NOT_SET", "api-encryption-key": "generated"}`)
	if err := os.WriteFile(h.file, []byte(`{"data-plane-openai-api-key": "sk-issued-value"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := h.run()

	if err != nil {
		t.Fatalf("platform-issued-keys.sh failed: %v\n%s", err, out)
	}
	doc := h.secret()
	if doc["data-plane-openai-api-key"] != "sk-issued-value" {
		t.Errorf("data-plane-openai-api-key = %q, want the value the host keeps", doc["data-plane-openai-api-key"])
	}
	if doc["api-encryption-key"] != "generated" {
		t.Errorf("api-encryption-key = %q, a key the file does not name must keep its value", doc["api-encryption-key"])
	}
	if strings.Contains(out, "sk-issued-value") {
		t.Errorf("the script printed a secret value:\n%s", out)
	}
	if !strings.Contains(out, "data-plane-openai-api-key") {
		t.Errorf("the script does not name the key it wrote:\n%s", out)
	}
}

func TestPlatformIssuedKeysWriteNothingWhenTheSecretAlreadyHoldsThem(t *testing.T) {
	h := newIssuedKeysHarness(t, `{"data-plane-openai-api-key": "sk-issued-value"}`)
	if err := os.WriteFile(h.file, []byte(`{"data-plane-openai-api-key": "sk-issued-value"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := h.run()

	if err != nil {
		t.Fatalf("platform-issued-keys.sh failed: %v\n%s", err, out)
	}
	if got := h.puts(); got != 0 {
		t.Errorf("the secret was written %d time(s), want none when nothing changes", got)
	}
}

func TestPlatformIssuedKeysLeaveTheSecretAloneWithoutTheFile(t *testing.T) {
	h := newIssuedKeysHarness(t, `{"data-plane-openai-api-key": "sk-NOT_SET"}`)

	out, err := h.run()

	if err != nil {
		t.Fatalf("a host without the file must not fail: %v\n%s", err, out)
	}
	if got := h.puts(); got != 0 {
		t.Errorf("the secret was written %d time(s) without a file", got)
	}
}

func TestPlatformIssuedKeysRefuseAnEmptyValue(t *testing.T) {
	h := newIssuedKeysHarness(t, `{"data-plane-openai-api-key": "sk-NOT_SET"}`)
	if err := os.WriteFile(h.file, []byte(`{"data-plane-openai-api-key": ""}`), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := h.run()

	if err == nil {
		t.Fatalf("an empty value was accepted:\n%s", out)
	}
	if !strings.Contains(out, "data-plane-openai-api-key") {
		t.Errorf("the error does not name the key:\n%s", out)
	}
	if got := h.puts(); got != 0 {
		t.Errorf("the secret was written %d time(s) with an invalid file", got)
	}
}

func TestStagingPlatformTaskWritesTheIssuedKeysAfterTheSeed(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	taskfile := string(data)
	seed := strings.Index(taskfile, "bash infra/helmfile/scripts/seed-aws-platform-secret.sh loop-runtime/staging/platform")
	issued := strings.Index(taskfile, "bash infra/staging/platform-issued-keys.sh loop-runtime/staging/platform")
	if issued < 0 {
		t.Fatal("taskfiles/staging.yml never runs infra/staging/platform-issued-keys.sh")
	}
	if seed < 0 || issued < seed {
		t.Error("the issued keys must be written after the seed, which creates the placeholders")
	}
}
