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

	"github.com/getloopscale/loop-runtime/infra/tests/testimages"
)

// infra/preprod/openbao-init.sh against a real OpenBao of the version the chart installs. Its
// seal is another OpenBao's transit key, the auto-unseal a test can have without a KMS: the
// vault is initialised with recovery keys and unseals itself, as under awskms. kubectl,
// helmfile and aws are stand-ins that keep what they are given in files.

const preprodOpenBaoImage = testimages.OpenBao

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
  *" get pod openbao-0"*) [[ -z "${NO_POD:-}" ]] ;;
  # The claim of a vault scaled to zero, and the server on an empty one.
  *" delete persistentvolumeclaim data-openbao-0"*) docker exec "$SERVER" rm -rf /tmp/data ;;
  *" scale statefulset/openbao --replicas=1"*) docker restart "$SERVER" >/dev/null ;;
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
cp "$STATE/secrets.openbao-init-token.BAO_TOKEN" "$STATE/root-token-seen"
[[ -z "${FAIL_HELMFILE:-}" ]] || { echo "release openbao-init failed" >&2; exit 1; }
docker exec -e BAO_TOKEN="$(cat "$STATE/secrets.openbao-init-token.BAO_TOKEN")" "$SERVER" bao auth enable kubernetes
`, 0o755)
	h.write(filepath.Join(h.bin, "aws"), `#!/usr/bin/env bash
echo "aws $*" >> "$STATE/arguments"
case "$*" in
  *"put-secret-value"*"loop-runtime/preprod/openbao-recovery"*"file:///dev/stdin"*)
    value="$(cat)"
    [[ -z "${NO_WRITE:-}" ]] || exit 254
    if [[ -n "${NO_KEYS_WRITE:-}" && "$value" == *recovery_keys* ]]; then printf '%s' "$value" > "$STATE/refused"; exit 254; fi
    [[ -n "${LOSES_WRITE:-}" ]] || printf '%s' "$value" > "$STATE/recovery"
    echo "version-$(wc -l < "$STATE/arguments")" | tee "$STATE/answered" ;;
  *"describe-secret"*"loop-runtime/preprod/openbao-recovery"*)
    current="$(cat "$STATE/answered")"
    [[ -z "${LOSES_WRITE:-}" ]] || current=version-of-before
    printf '{"VersionIdsToStages": {"%s": ["AWSCURRENT"]}}' "$current" ;;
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

// run takes the script and its arguments in one string, with a caller's xtrace on.
func (h *openBaoHarness) run(command string, env ...string) (string, error) {
	h.t.Helper()
	words := strings.Fields(command)
	cmd := exec.Command("bash", append([]string{"-x", filepath.Join(repoRoot(), "infra", "preprod", words[0])}, words[1:]...)...)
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
}

func (h *openBaoHarness) recovery(file string) recoverySecret {
	h.t.Helper()
	var s recoverySecret
	if err := json.Unmarshal([]byte(h.file(file)), &s); err != nil {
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

// assertNoRootToken checks that the token the openbao-init release ran with is gone everywhere.
func (h *openBaoHarness) assertNoRootToken() {
	h.t.Helper()
	root := h.file("root-token-seen")
	if root == "" {
		h.t.Fatal("the release ran with no root token")
	}
	if exec.Command("docker", "exec", "-e", "BAO_TOKEN="+root, h.server, "bao", "token", "lookup").Run() == nil {
		h.t.Error("the root token still works")
	}
	if h.file("secrets.openbao-init-token.BAO_TOKEN") != "" {
		h.t.Error("the root token is still in the cluster")
	}
	if strings.Contains(h.file("recovery"), root) {
		h.t.Error("the root token is in Secrets Manager")
	}
}

const (
	roleIDFile   = "core.loop-runtime-openbao-approle.OPENBAO_VAULT_ROLE_ID"
	secretIDFile = "core.loop-runtime-openbao-approle.OPENBAO_VAULT_SECRET_ID"
)

func TestOpenBaoIsInitialisedOnceWithItsKeysInSecretsManagerOnly(t *testing.T) {
	h := newOpenBaoHarness(t, true)
	if out, err := h.run("openbao-ready.sh"); err == nil || !strings.Contains(out, "openbao-init") {
		t.Errorf("err = %v; a vault that is not initialised is not ready, and the way on is the action openbao-init:\n%s", err, out)
	}

	out, err := h.run("openbao-init.sh")
	if err != nil {
		t.Fatalf("openbao-init.sh: %v\n%s", err, out)
	}
	done := h.recovery("recovery")
	if len(done.Keys) != 5 {
		t.Fatalf("Secrets Manager holds %d recovery keys, want 5", len(done.Keys))
	}
	h.assertNoRootToken()
	roleID, secretID := h.file(roleIDFile), h.file(secretIDFile)
	if out, err := exec.Command("docker", "exec", h.server, "bao", "write", "auth/approle/login", "role_id="+roleID, "secret_id="+secretID).CombinedOutput(); err != nil {
		t.Errorf("loop-runtime-api cannot log in with what core holds: %v\n%s", err, out)
	}
	if got := h.file("core.openbao-spki-pin.OPENBAO_SPKI_PIN_SHA256"); got != h.pin {
		t.Errorf("pin = %q, want %s", got, h.pin)
	}
	h.assertNothingLeaked(out, append(done.Keys, h.file("root-token-seen"), roleID, secretID)...)

	// The seal opens the vault after a restart, and the install finds it ready and tells core
	// where it is.
	dockerRun(t, "restart", h.server)
	if out, err := h.run("openbao-ready.sh"); err != nil {
		t.Fatalf("openbao-ready.sh on a finished vault: %v\n%s", err, out)
	}
	for _, want := range []string{"10.50.140.7", "30200", "openbao-secrets-cluster"} {
		if !strings.Contains(h.file("core.address"), want) {
			t.Errorf("core's address for OpenBao lacks %s", want)
		}
	}

	// A vault in use is initialised once, and not thrown away by a typo.
	for _, command := range []string{"openbao-init.sh", "openbao-init.sh --recreate-vault"} {
		if out, err := h.run(command); err == nil {
			t.Errorf("%s ran on a vault in use:\n%s", command, out)
		}
	}
	if h.recovery("recovery").Keys[0] != done.Keys[0] || h.file(secretIDFile) != secretID {
		t.Error("a refused run replaced the keys or the AppRole")
	}
	// Nothing here may read the recovery keys: three of them make a root token.
	if strings.Contains(h.file("arguments"), "get-secret-value") {
		t.Error("a script read the recovery keys back")
	}
}

// A run that stops halfway leaves a vault nobody can finish: it says so, leaves no root token,
// and the vault, still empty, is made again.
func TestOpenBaoInitThatStopsHalfwayStartsOverOnANewVault(t *testing.T) {
	for name, tc := range map[string]struct{ env, keysIn, says string }{
		"the recovery keys cannot be stored": {"NO_KEYS_WRITE=1", "refused", "lost"},
		"the release fails":                  {"FAIL_HELMFILE=1", "recovery", "recreate"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newOpenBaoHarness(t, true)
			first, err := h.run("openbao-init.sh", tc.env)
			if err == nil || !strings.Contains(first, tc.says) || !strings.Contains(first, "--recreate-vault") {
				t.Fatalf("err = %v; want a failure that says %q and how to start over:\n%s", err, tc.says, first)
			}
			keys := h.recovery(tc.keysIn).Keys
			if len(keys) != 5 {
				t.Fatalf("the stand-in saw %d keys, want 5", len(keys))
			}
			h.assertNothingLeaked(first, keys...)
			if h.file("root-token-seen") != "" {
				h.assertNoRootToken()
			}
			if out, err := h.run("openbao-init.sh"); err == nil || !strings.Contains(out, "already initialised") {
				t.Errorf("err = %v; a second run must refuse the initialised vault:\n%s", err, out)
			}
			if out, err := h.run("openbao-ready.sh"); err == nil {
				t.Errorf("a vault without loop-runtime-api's AppRole is not ready:\n%s", out)
			}
			if out, err := h.run("openbao-init.sh --recreate-vault"); err != nil {
				t.Fatalf("starting over: %v\n%s", err, out)
			}
			if again := h.recovery("recovery").Keys; len(again) != 5 || again[0] == keys[0] {
				t.Error("the new vault's keys are not in Secrets Manager")
			}
			h.assertNoRootToken()
		})
	}
}

func TestOpenBaoIsNotInitialisedWhenItsKeysCouldBeLost(t *testing.T) {
	for name, tc := range map[string]struct {
		seal      bool
		env, says string
	}{
		"the secret cannot be written":   {true, "NO_WRITE=1", "cannot write"},
		"the write did not take effect":  {true, "LOSES_WRITE=1", "cannot write"},
		"the vault does not auto-unseal": {false, "UNUSED=1", "no KMS seal"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newOpenBaoHarness(t, tc.seal)
			out, err := h.run("openbao-init.sh", tc.env)
			if err == nil || !strings.Contains(out, tc.says) {
				t.Errorf("err = %v; want a refusal that says %q:\n%s", err, tc.says, out)
			}
			if h.initialized() {
				t.Error("the vault was initialised")
			}
			if h.file("recovery") != "placeholder" {
				t.Error("the secret changed")
			}
		})
	}
}
