// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// infra/preprod/openbao-init.sh against a real OpenBao of the version the chart installs. Its
// seal is another OpenBao's transit key, the auto-unseal a test can have without a KMS: the
// vault is initialised with recovery keys and unseals itself, as under awskms. kubectl,
// helmfile and aws are stand-ins that keep what they are given in files.

const preprodOpenBaoImage = "quay.io/openbao/openbao:2.5.4"

type openBaoHarness struct {
	t                *testing.T
	dir, bin, server string
	pin              string
}

func dockerRun(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func newOpenBaoHarness(t *testing.T, seal bool) *openBaoHarness {
	t.Helper()
	if err := exec.Command("docker", "info").Run(); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("docker does not answer, and CI must run this test: %v", err)
		}
		t.Skip("docker does not answer (https://github.com/getloopscale/loop-runtime/issues/68)")
	}
	id := fmt.Sprintf("openbao-init-test-%d", time.Now().UnixNano())
	h := &openBaoHarness{t: t, dir: t.TempDir(), bin: t.TempDir(), server: id + "-server"}
	dockerRun(t, "network", "create", id)
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", id).Run() })

	config := "storage \"file\" {\n  path = \"/tmp/data\"\n}\nlistener \"tcp\" {\n  address = \"127.0.0.1:8200\"\n  tls_disable = 1\n}\n"
	if seal {
		transit := id + "-transit"
		dockerRun(t, "run", "-d", "--name", transit, "--network", id, "-e", "BAO_ADDR=http://127.0.0.1:8200", "-e", "BAO_TOKEN=transit",
			"--entrypoint", "bao", preprodOpenBaoImage, "server", "-dev", "-dev-root-token-id=transit", "-dev-listen-address=0.0.0.0:8200")
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", transit).Run() })
		h.eventually("the transit seal", func() bool {
			return exec.Command("docker", "exec", transit, "bao", "secrets", "enable", "transit").Run() == nil
		})
		config += fmt.Sprintf("seal \"transit\" {\n  address = \"http://%s:8200\"\n  token = \"transit\"\n  key_name = \"unseal\"\n  mount_path = \"transit/\"\n}\n", transit)
	}
	file := filepath.Join(h.dir, "config.hcl")
	h.write(file, config, 0o644)
	if err := os.Chmod(h.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(spki)
	h.pin = hex.EncodeToString(sum[:])
	h.write(filepath.Join(h.dir, "tls.crt"), string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), 0o644)

	// What a pod has mounted, which OpenBao reads when auth/kubernetes is configured.
	account := filepath.Join(h.dir, "serviceaccount")
	if err := os.Mkdir(account, 0o755); err != nil {
		t.Fatal(err)
	}
	h.write(filepath.Join(account, "ca.crt"), h.file("tls.crt"), 0o644)
	h.write(filepath.Join(account, "token"), "unused", 0o644)

	dockerRun(t, "run", "-d", "--name", h.server, "--network", id, "--user", "100:1000", "-e", "BAO_ADDR=http://127.0.0.1:8200",
		"-v", file+":/config.hcl:ro",
		"-v", account+":/var/run/secrets/kubernetes.io/serviceaccount:ro", "--entrypoint", "bao", preprodOpenBaoImage, "server", "-config=/config.hcl")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", h.server).Run() })

	// What Terraform creates the secret with: a value that is not one.
	h.write(filepath.Join(h.dir, "recovery"), "placeholder", 0o600)

	h.write(filepath.Join(h.bin, "kubectl"), `#!/usr/bin/env bash
echo "kubectl $*" >> "$STATE/arguments"
case "$*" in
  *" exec "*)
    interactive=()
    while [[ "$1" != -- ]]; do [[ "$1" != -i ]] || interactive=(-i); shift; done
    shift
    exec docker exec "${interactive[@]}" "$SERVER" "$@" ;;
  *" create namespace "*) echo '{"kind": "Namespace", "metadata": {"name": "loop-runtime-system"}}' ;;
  *" get nodes"*) echo '{"items": [{"status": {"addresses": [{"type": "InternalIP", "address": "10.50.140.7"}, {"type": "Hostname", "address": "n"}]}}]}' ;;
  *" get secret openbao-tls"*) base64 -w0 < "$STATE/tls.crt" ;;
  *" get secret loop-runtime-openbao-approle"*)
    [[ ! -e "$STATE/core.loop-runtime-openbao-approle.OPENBAO_VAULT_ROLE_ID" ]] || printf 'role '
    [[ ! -e "$STATE/core.loop-runtime-openbao-approle.OPENBAO_VAULT_SECRET_ID" ]] || printf secret ;;
  *" delete secret openbao-init-token"*) rm -f "$STATE/secrets.openbao-init-token.BAO_TOKEN" ;;
  *" apply "*)
    manifest="$(cat)"
    context="$2"
    if [[ "$(jq -r .kind <<<"$manifest")" == Secret ]]; then
      name="$(jq -r .metadata.name <<<"$manifest")"
      key="$(jq -r '.stringData | keys[0]' <<<"$manifest")"
      jq -rj --arg key "$key" '.stringData[$key]' <<<"$manifest" > "$STATE/$context.$name.$key"
    elif [[ "$(jq -r .kind <<<"$manifest")" == List ]]; then
      printf '%s' "$manifest" > "$STATE/$context.address"
    fi ;;
esac
`, 0o755)
	// The release's job needs the token in the cluster, and mounts auth/kubernetes.
	h.write(filepath.Join(h.bin, "helmfile"), `#!/usr/bin/env bash
echo "helmfile $*" >> "$STATE/arguments"
[[ -z "${FAIL_HELMFILE:-}" ]] || { echo "release openbao-init failed" >&2; exit 1; }
docker exec -e BAO_TOKEN="$(cat "$STATE/secrets.openbao-init-token.BAO_TOKEN")" "$SERVER" bao auth enable kubernetes
`, 0o755)
	h.write(filepath.Join(h.bin, "aws"), `#!/usr/bin/env bash
echo "aws $*" >> "$STATE/arguments"
case "$*" in
  *"get-secret-value"*"loop-runtime/preprod/openbao-recovery"*) [[ -z "${NO_READ:-}" ]] || exit 254; cat "$STATE/recovery" ;;
  *"put-secret-value"*"loop-runtime/preprod/openbao-recovery"*"file:///dev/stdin"*)
    value="$(cat)"
    [[ -z "${NO_WRITE:-}" ]] || exit 254
    printf '%s' "$value" > "$STATE/recovery" ;;
  *) exit 2 ;;
esac
`, 0o755)
	return h
}

func (h *openBaoHarness) write(path, content string, mode os.FileMode) {
	h.t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		h.t.Fatal(err)
	}
}

func (h *openBaoHarness) eventually(what string, ok func() bool) {
	h.t.Helper()
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(300 * time.Millisecond) {
		if ok() {
			return
		}
	}
	h.t.Fatalf("timed out waiting for %s", what)
}

func (h *openBaoHarness) run(env ...string) (string, error) {
	h.t.Helper()
	cmd := exec.Command("bash", "-x", filepath.Join(repoRoot(), "infra", "preprod", "openbao-init.sh"))
	cmd.Env = append(os.Environ(), "PATH="+h.bin+":"+os.Getenv("PATH"), "STATE="+h.dir, "SERVER="+h.server,
		"OPENBAO_AWS_KMS_KEY_ID=unused", "OPENBAO_POLL_SECONDS=0.2", "OPENBAO_TIMEOUT_SECONDS=30")
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (h *openBaoHarness) file(name string) string {
	b, err := os.ReadFile(filepath.Join(h.dir, name))
	if err != nil {
		return ""
	}
	return string(b)
}

type recoverySecret struct {
	Keys []string `json:"recovery_keys_b64"`
	Root string   `json:"root_token"`
}

func (h *openBaoHarness) recovery() recoverySecret {
	h.t.Helper()
	var s recoverySecret
	if err := json.Unmarshal([]byte(h.file("recovery")), &s); err != nil {
		h.t.Fatalf("the recovery secret is not JSON: %v", err)
	}
	return s
}

func (h *openBaoHarness) initialized() bool {
	h.t.Helper()
	out, _ := exec.Command("docker", "exec", h.server, "bao", "status", "-format=json").Output()
	var s struct{ Initialized bool }
	if err := json.Unmarshal(out, &s); err != nil {
		h.t.Fatalf("bao status: %v\n%s", err, out)
	}
	return s.Initialized
}

// assertNothingLeaked looks for every secret in what was printed and in every command line.
func (h *openBaoHarness) assertNothingLeaked(output string, secrets ...string) {
	h.t.Helper()
	for _, s := range secrets {
		if s == "" {
			h.t.Error("an empty secret proves nothing")
		} else if strings.Contains(output, s) {
			h.t.Error("the output holds a secret")
		} else if strings.Contains(h.file("arguments"), s) {
			h.t.Error("a command line holds a secret")
		}
	}
}

func TestOpenBaoIsInitialisedWithItsKeysInSecretsManagerOnly(t *testing.T) {
	h := newOpenBaoHarness(t, true)

	// The release fails after the vault is initialised: the run stops, and the next continues.
	first, err := h.run("FAIL_HELMFILE=1")
	if err == nil {
		t.Fatalf("a failed release must fail the run:\n%s", first)
	}
	interrupted := h.recovery()
	if len(interrupted.Keys) != 5 || interrupted.Root == "" {
		t.Fatalf("after the interruption the secret holds %d keys, root token present: %t; want five and the token", len(interrupted.Keys), interrupted.Root != "")
	}
	second, err := h.run()
	if err != nil {
		t.Fatalf("the second run did not continue: %v\n%s", err, second)
	}

	done := h.recovery()
	if strings.Join(done.Keys, ",") != strings.Join(interrupted.Keys, ",") {
		t.Error("the recovery keys changed")
	}
	if done.Root != "" || h.file("secrets.openbao-init-token.BAO_TOKEN") != "" {
		t.Error("the root token is still stored")
	}
	if exec.Command("docker", "exec", "-e", "BAO_TOKEN="+interrupted.Root, h.server, "bao", "token", "lookup").Run() == nil {
		t.Error("the root token still works")
	}

	roleID, secretID := h.file("core.loop-runtime-openbao-approle.OPENBAO_VAULT_ROLE_ID"), h.file("core.loop-runtime-openbao-approle.OPENBAO_VAULT_SECRET_ID")
	if out, err := exec.Command("docker", "exec", h.server, "bao", "write", "auth/approle/login", "role_id="+roleID, "secret_id="+secretID).CombinedOutput(); err != nil {
		t.Errorf("loop-runtime-api cannot log in with what core holds: %v\n%s", err, out)
	}
	if got := h.file("core.openbao-spki-pin.OPENBAO_SPKI_PIN_SHA256"); got != h.pin {
		t.Errorf("pin = %q, want %s", got, h.pin)
	}
	for _, want := range []string{"10.50.140.7", "30200", "openbao-secrets-cluster"} {
		if !strings.Contains(h.file("core.address"), want) {
			t.Errorf("core's address for OpenBao lacks %s", want)
		}
	}
	h.assertNothingLeaked(first+second, append(interrupted.Keys, interrupted.Root, roleID, secretID)...)

	// The seal opens the vault after a restart, and a third run changes neither keys nor AppRole.
	dockerRun(t, "restart", h.server)
	if out, err := h.run(); err != nil {
		t.Fatalf("a run on a finished vault failed: %v\n%s", err, out)
	}
	if h.recovery().Keys[0] != done.Keys[0] || h.file("core.loop-runtime-openbao-approle.OPENBAO_VAULT_SECRET_ID") != secretID {
		t.Error("a run on a finished vault replaced its keys or its AppRole")
	}
}

func TestOpenBaoIsNotInitialisedWhenItsKeysCouldBeLost(t *testing.T) {
	for name, tc := range map[string]struct {
		seal     bool
		recovery string
		env      string
		says     string
	}{
		"the secret cannot be read":      {true, "placeholder", "NO_READ=1", "cannot read"},
		"the secret cannot be written":   {true, "placeholder", "NO_WRITE=1", "cannot write"},
		"the secret holds other keys":    {true, `{"recovery_keys_b64":["a"]}`, "", "another one"},
		"the vault does not auto-unseal": {false, "placeholder", "", "no KMS seal"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newOpenBaoHarness(t, tc.seal)
			h.write(filepath.Join(h.dir, "recovery"), tc.recovery, 0o600)
			out, err := h.run(tc.env)
			if err == nil || !strings.Contains(out, tc.says) {
				t.Errorf("err = %v; want a refusal that says %q:\n%s", err, tc.says, out)
			}
			if h.initialized() {
				t.Error("the vault was initialised")
			}
			if h.file("recovery") != tc.recovery {
				t.Error("the secret changed")
			}
		})
	}
}
