// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The sandbox service of staging (getloopscale/loop-sandbox) runs on the host's Docker,
// started by infra/staging/sandbox.sh from `task staging:platform`, so that the nightly
// rebuild and every deploy bring it up with the rest of the platform.

// fakeSandboxDocker stands in for docker. It answers the two lookups of the VPC's
// network, records every call in $FAKE_STATE/calls and, for `compose`, copies the env
// file it was given to $FAKE_STATE/env. With FAKE_IMAGE_MISSING set, `image inspect` fails,
// as it does for an image the host does not have. What `login` reads on stdin goes to
// $FAKE_STATE/login.stdin.
const fakeSandboxDocker = `#!/usr/bin/env bash
set -euo pipefail
echo "$*" >>"$FAKE_STATE/calls"
echo "${DOCKER_HOST:-host} $*" >>"$FAKE_STATE/daemons"
if [ "$1" = "--config" ]; then shift 2; fi
case "$1 ${2:-}" in
  "image inspect") [ -z "${FAKE_IMAGE_MISSING:-}" ] || exit 1 ;;
  "images --format") [ -z "${DOCKER_HOST:-}" ] && echo "ghcr.io/getloopscale/loopsandbox:template-codex-1" ;;
  save*) echo image-tar ;;
  load*) cat >"$FAKE_STATE/loaded" ;;
  login*) cat >"$FAKE_STATE/login.stdin" ;;
  "network ls")
    case "$*" in *"label=aws-emulator.vpc-id=vpc-core"*) echo net-core ;; esac ;;
  "network inspect") echo 10.40.0.1 ;;
  compose*)
    prev=""
    for arg in "$@"; do
      if [ "$prev" = "--env-file" ]; then cp "$arg" "$FAKE_STATE/env"; fi
      prev="$arg"
    done ;;
esac
exit 0
`

const fakeSandboxYq = `#!/usr/bin/env bash
case "$1" in
  *loopsandbox*) echo sha-abc1234 ;;
  *registry*) echo ghcr.io/getloopscale/ ;;
esac
`

// sandboxRootlessHost stands in for what sandbox-docker.sh prints on the host.
const sandboxRootlessHost = "unix:///run/user/990/docker.sock"

type sandboxHost struct {
	t     *testing.T
	bin   string
	state string
}

func newSandboxHost(t *testing.T) sandboxHost {
	t.Helper()
	h := sandboxHost{t: t, bin: t.TempDir(), state: t.TempDir()}
	for name, body := range map[string]string{
		"docker": fakeSandboxDocker,
		"yq":     fakeSandboxYq,
		"curl":   "#!/usr/bin/env bash\necho \"$*\" >>\"$FAKE_STATE/curl\"\nexit 0\n",
		"sleep":  "#!/usr/bin/env bash\nexit 0\n",
	} {
		if err := os.WriteFile(filepath.Join(h.bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

func (h sandboxHost) run(env []string, args ...string) (stdout, stderr string, err error) {
	h.t.Helper()
	cmd := exec.Command("bash", append([]string{filepath.Join(repoRoot(), "infra", "staging", "sandbox.sh")}, args...)...)
	// DOCKER_HOST empty, as on CI's runner: the host's daemon is the default socket, and a
	// runner that gives its jobs a daemon of their own sets one.
	cmd.Env = append(append(os.Environ(), "DOCKER_HOST=", "PATH="+h.bin+":"+os.Getenv("PATH"), "FAKE_STATE="+h.state,
		"SANDBOX_STATE_DIR="+filepath.Join(h.state, "sandbox"), "SANDBOX_DOCKER_HOST="+sandboxRootlessHost), env...)
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	return out.String(), errOut.String(), err
}

func (h sandboxHost) file(name string) string {
	h.t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.state, name))
	if err != nil {
		h.t.Fatalf("read %s: %v", name, err)
	}
	return string(raw)
}

func TestSandboxAddressIsTheGatewayOfTheCoreVPC(t *testing.T) {
	h := newSandboxHost(t)

	out, stderr, err := h.run([]string{"LOOP_RUNTIME_VPC_ID=vpc-core"}, "address")

	if err != nil {
		t.Fatalf("sandbox.sh address: %v\n%s", err, stderr)
	}
	if got := strings.TrimSpace(out); got != "http://10.40.0.1:8090" {
		t.Errorf("address = %q, want http://10.40.0.1:8090: the console's pods reach the host at the VPC's gateway", got)
	}
}

func TestSandboxAddressFailsWhileTheVPCDoesNotExist(t *testing.T) {
	h := newSandboxHost(t)

	_, stderr, err := h.run([]string{"LOOP_RUNTIME_VPC_ID=vpc-other"}, "address")

	if err == nil || !strings.Contains(stderr, "vpc-other") {
		t.Errorf("err = %v, stderr = %q; want a failure that names the VPC", err, stderr)
	}
}

func TestSandboxUpRunsThePinnedImageBehindTheConsolesKey(t *testing.T) {
	h := newSandboxHost(t)

	_, stderr, err := h.run([]string{"LOOP_RUNTIME_VPC_ID=vpc-core", "SANDBOX_GATEWAY_PUBKEY=cHVibGlj"}, "up")

	if err != nil {
		t.Fatalf("sandbox.sh up: %v\n%s", err, stderr)
	}
	env := h.file("env")
	for _, want := range []string{
		"SANDBOX_IMAGE=ghcr.io/getloopscale/loopsandbox:sha-abc1234",
		"SANDBOX_GATEWAY_PUBKEY=cHVibGlj",
		"SANDBOX_BIND=10.40.0.1:8090",
	} {
		if !strings.Contains(env, want+"\n") {
			t.Errorf("the compose env file lacks %q:\n%s", want, redactSandboxEnv(env))
		}
	}
	if !regexp.MustCompile(`(?m)^SANDBOX_DB_PASSWORD=[0-9a-f]{48}$`).MatchString(env) ||
		!regexp.MustCompile(`(?m)^SANDBOX_SECRETS_KEY=[0-9a-f]{64}$`).MatchString(env) {
		t.Errorf("the compose env file lacks a generated database password or secrets key:\n%s", redactSandboxEnv(env))
	}
	if calls := h.file("calls"); !strings.Contains(calls, "up -d --wait") {
		t.Errorf("docker compose was not asked to start the service:\n%s", calls)
	}
	if probes := h.file("curl"); !strings.Contains(probes, "http://10.40.0.1:8090/v1/readyz") {
		t.Errorf("the API's readiness was not checked at its address:\n%s", probes)
	}
}

func TestSandboxUpKeepsItsDatabasePasswordAcrossRuns(t *testing.T) {
	// The password is set when the database volume is first initialised: a new one on
	// the next deploy would lock the API out of its own database.
	h := newSandboxHost(t)
	env := []string{"LOOP_RUNTIME_VPC_ID=vpc-core", "SANDBOX_GATEWAY_PUBKEY=cHVibGlj"}
	password := regexp.MustCompile(`(?m)^SANDBOX_DB_PASSWORD=.*$`)

	if _, stderr, err := h.run(env, "up"); err != nil {
		t.Fatalf("first up: %v\n%s", err, stderr)
	}
	first := password.FindString(h.file("env"))
	if _, stderr, err := h.run(env, "up"); err != nil {
		t.Fatalf("second up: %v\n%s", err, stderr)
	}

	if second := password.FindString(h.file("env")); first == "" || first != second {
		t.Error("the database password changed between two runs of up")
	}
}

func TestSandboxUpRefusesToStartWithoutTheConsolesKey(t *testing.T) {
	h := newSandboxHost(t)

	_, stderr, err := h.run([]string{"LOOP_RUNTIME_VPC_ID=vpc-core"}, "up")

	if err == nil || !strings.Contains(stderr, "SANDBOX_GATEWAY_PUBKEY") {
		t.Errorf("err = %v, stderr = %q; want a failure that names SANDBOX_GATEWAY_PUBKEY", err, stderr)
	}
	if _, statErr := os.Stat(filepath.Join(h.state, "calls")); statErr == nil {
		if strings.Contains(h.file("calls"), "compose") {
			t.Error("the service was started without a key to trust")
		}
	}
}

func redactSandboxEnv(env string) string {
	return regexp.MustCompile(`(?m)^(SANDBOX_DB_PASSWORD|SANDBOX_SECRETS_KEY)=.*$`).ReplaceAllString(env, "$1=<redacted>")
}

// The service has to be part of what a rebuild brings up and takes down: installed by
// hand, it would be gone after the nightly rebuild.
func TestStagingPlatformStartsTheSandboxBeforeTheConsoleThatCallsIt(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	taskfile := string(raw)
	up := strings.Index(taskfile, "infra/staging/sandbox.sh up")
	coreSync := strings.Index(taskfile, "-f infra/helmfile/core.helmfile.yaml.gotmpl -e staging")
	if up < 0 {
		t.Fatal("taskfiles/staging.yml never runs infra/staging/sandbox.sh up")
	}
	if coreSync < 0 || up > coreSync {
		t.Error("the sandbox service starts after the core sync: loop-console would be installed with an address nothing answers at")
	}
	if !strings.Contains(taskfile, "LOOP_RUNTIME_SANDBOX_API_URL") {
		t.Error("staging:platform does not export LOOP_RUNTIME_SANDBOX_API_URL, which the console's values read")
	}
	down := taskfile[strings.Index(taskfile, "\n  down:"):]
	if !strings.Contains(down, "infra/staging/sandbox.sh down") {
		t.Error("staging:down leaves the sandbox service and its sandboxes behind")
	}
}

func TestTheStagingConsoleIsPointedAtTheSandbox(t *testing.T) {
	values, err := os.ReadFile(filepath.Join(repoRoot(), "infra/helmfile/values/staging/loop-console.yaml.gotmpl"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`sandboxApiUrl:\s*\{\{\s*env "LOOP_RUNTIME_SANDBOX_API_URL"`).Match(values) {
		t.Error("values/staging/loop-console.yaml.gotmpl does not set config.sandboxApiUrl from LOOP_RUNTIME_SANDBOX_API_URL")
	}
	environment, err := os.ReadFile(filepath.Join(repoRoot(), "infra/helmfile/environments/staging.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^\s+loopsandbox: "sha-[0-9a-f]{7}"`).Match(environment) {
		t.Error("environments/staging.yaml pins no loopsandbox image (platformImages.tags.loopsandbox: sha-<7 hex>)")
	}
}

func TestStagingValidateSelectsTheSandboxJourney(t *testing.T) {
	script, _ := validateScript(t)
	journeys := regexp.MustCompile(`(?m)^JOURNEYS="\$\{VALIDATE_JOURNEYS:-([^}]*)\}"`).FindStringSubmatch(script)
	if journeys == nil {
		t.Fatal("infra/validate/validate.sh declares no default JOURNEYS")
	}
	selected := false
	for _, label := range strings.Split(journeys[1], "||") {
		if strings.TrimSpace(label) == "sandbox" {
			selected = true
		}
	}
	if !selected {
		t.Errorf("JOURNEYS is %q: it does not select sandbox, so no deploy proves a sandbox can be created", journeys[1])
	}
	spec, err := os.ReadFile(filepath.Join(repoRoot(), "infra/tests/livetest/dogfood/journey_sandbox_live_test.go"))
	if err != nil {
		t.Fatalf("no spec for the sandbox journey: %v", err)
	}
	if !regexp.MustCompile(`Label\([^)]*"sandbox"`).Match(spec) {
		t.Error("journey_sandbox_live_test.go carries no sandbox label: the filter would select nothing of it")
	}
	if regexp.MustCompile(`\bSkip\(`).Match(spec) {
		t.Error("the sandbox journey calls Skip: a step that cannot run must fail, not pass as skipped")
	}
}

// Once the signing key exists, loop-console signs every call it forwards to
// loop-runtime-api as well. An API that trusts no key then answers 401 to all of them,
// which took the whole console down on staging.
func TestTheStagingAPITrustsTheKeyTheConsoleSignsWith(t *testing.T) {
	values, err := os.ReadFile(filepath.Join(repoRoot(), "infra/helmfile/values/staging/loop-runtime-api.yaml.gotmpl"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`loopRuntimeServiceAuthEd25519PublicCurrent:\s*\{\{\s*requiredEnv "LOOP_RUNTIME_SERVICE_AUTH_ED25519_PUBLIC_KEY"`).Match(values) {
		t.Error("values/staging/loop-runtime-api.yaml.gotmpl does not set config.loopRuntimeServiceAuthEd25519PublicCurrent from LOOP_RUNTIME_SERVICE_AUTH_ED25519_PUBLIC_KEY")
	}
	taskfile, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(taskfile), "export LOOP_RUNTIME_SERVICE_AUTH_ED25519_PUBLIC_KEY") {
		t.Error("staging:platform does not export LOOP_RUNTIME_SERVICE_AUTH_ED25519_PUBLIC_KEY for the core sync")
	}
}

// The platform MCP server signs with a key of its own (#399): the API trusts it under
// the MCP server's name, and LoopSandbox, which the MCP server's sandbox tools call,
// trusts it next to loop-console's.
func TestTheStagingAPIAndSandboxTrustTheMCPServersKey(t *testing.T) {
	values, err := os.ReadFile(filepath.Join(repoRoot(), "infra/helmfile/values/staging/loop-runtime-api.yaml.gotmpl"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`loopRuntimeServiceAuthMcpEd25519PublicCurrent:\s*\{\{\s*requiredEnv "LOOP_RUNTIME_SERVICE_AUTH_MCP_ED25519_PUBLIC_KEY"`).Match(values) {
		t.Error("values/staging/loop-runtime-api.yaml.gotmpl does not set config.loopRuntimeServiceAuthMcpEd25519PublicCurrent from LOOP_RUNTIME_SERVICE_AUTH_MCP_ED25519_PUBLIC_KEY")
	}
	taskfile, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(taskfile), "export LOOP_RUNTIME_SERVICE_AUTH_MCP_ED25519_PUBLIC_KEY") {
		t.Error("staging:platform does not export LOOP_RUNTIME_SERVICE_AUTH_MCP_ED25519_PUBLIC_KEY for the core sync")
	}
	if !strings.Contains(string(taskfile), `export SANDBOX_GATEWAY_PUBKEY="$LOOP_RUNTIME_SERVICE_AUTH_ED25519_PUBLIC_KEY,$LOOP_RUNTIME_SERVICE_AUTH_MCP_ED25519_PUBLIC_KEY"`) {
		t.Error("staging:platform does not give LoopSandbox both the console's and the MCP server's public keys")
	}
}

// ghcr.io refuses an anonymous pull, and the host's Docker keeps no login. An image the
// host does not have is pulled from its own registry with the credential the host keeps
// in ghcr-pull.json, under the name the pin uses (#475).
func TestSandboxUpPullsAMissingImageWithTheGHCRCredential(t *testing.T) {
	h := newSandboxHost(t)
	cred := filepath.Join(h.state, "ghcr-pull.json")
	if err := os.WriteFile(cred, []byte(`{"username": "puller", "password": "pull-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	_, stderr, err := h.run([]string{"LOOP_RUNTIME_VPC_ID=vpc-core", "SANDBOX_GATEWAY_PUBKEY=cHVibGlj",
		"GHCR_PULL_FILE=" + cred, "FAKE_IMAGE_MISSING=1"}, "up")

	if err != nil {
		t.Fatalf("sandbox.sh up: %v\n%s", err, stderr)
	}
	calls := h.file("calls")
	for _, want := range []string{
		"login --username puller --password-stdin ghcr.io",
		"pull --quiet ghcr.io/getloopscale/loopsandbox:sha-abc1234",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("docker was not asked to %q:\n%s", want, calls)
		}
	}
	if strings.Contains(calls, " tag ") {
		t.Errorf("the image comes under the name the pin uses; nothing needs a tag:\n%s", calls)
	}
	if strings.Contains(calls, "pull-secret") || strings.Contains(stderr, "pull-secret") {
		t.Error("the GHCR password reached a command line or the log")
	}
	if got := h.file("login.stdin"); strings.TrimSpace(got) != "pull-secret" {
		t.Errorf("docker login read %q on stdin, want the GHCR password", got)
	}
	if !strings.Contains(h.file("env"), "SANDBOX_IMAGE=ghcr.io/getloopscale/loopsandbox:sha-abc1234\n") {
		t.Error("the service must run under the name the pin uses")
	}
}

// The forge's registry mirror is gone: a registry-mirror.json left on a host is not read.
func TestSandboxUpIgnoresAForgeMirrorFile(t *testing.T) {
	h := newSandboxHost(t)
	mirror := filepath.Join(h.state, "registry-mirror.json")
	if err := os.WriteFile(mirror, []byte(`{"upstream": "ghcr.io", "mirror": "git.example.com", "username": "puller", "password": "mirror-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	_, stderr, err := h.run([]string{"LOOP_RUNTIME_VPC_ID=vpc-core", "SANDBOX_GATEWAY_PUBKEY=cHVibGlj",
		"REGISTRY_MIRROR_FILE=" + mirror, "GHCR_PULL_FILE=" + filepath.Join(h.state, "absent.json"), "FAKE_IMAGE_MISSING=1"}, "up")

	if err != nil {
		t.Fatalf("sandbox.sh up: %v\n%s", err, stderr)
	}
	if calls := h.file("calls"); strings.Contains(calls, "git.example.com") {
		t.Errorf("docker was sent to the forge mirror:\n%s", calls)
	}
}

func TestSandboxUpDoesNotPullAnImageTheHostHas(t *testing.T) {
	h := newSandboxHost(t)
	cred := filepath.Join(h.state, "ghcr-pull.json")
	if err := os.WriteFile(cred, []byte(`{"username": "puller", "password": "pull-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	_, stderr, err := h.run([]string{"LOOP_RUNTIME_VPC_ID=vpc-core", "SANDBOX_GATEWAY_PUBKEY=cHVibGlj",
		"GHCR_PULL_FILE=" + cred}, "up")

	if err != nil {
		t.Fatalf("sandbox.sh up: %v\n%s", err, stderr)
	}
	if calls := h.file("calls"); strings.Contains(calls, "login") || strings.Contains(calls, "pull --quiet ghcr.io/getloopscale/loopsandbox") {
		t.Errorf("the host has the image, yet docker pulled it:\n%s", calls)
	}
}

func TestSandboxUpLeavesAMissingImageToComposeWithoutACredential(t *testing.T) {
	h := newSandboxHost(t)

	_, stderr, err := h.run([]string{"LOOP_RUNTIME_VPC_ID=vpc-core", "SANDBOX_GATEWAY_PUBKEY=cHVibGlj",
		"GHCR_PULL_FILE=" + filepath.Join(h.state, "absent.json"), "FAKE_IMAGE_MISSING=1"}, "up")

	if err != nil {
		t.Fatalf("sandbox.sh up: %v\n%s", err, stderr)
	}
	calls := h.file("calls")
	if strings.Contains(calls, "login") {
		t.Errorf("no credential file, yet docker login was called:\n%s", calls)
	}
	if !strings.Contains(calls, "up -d --wait") {
		t.Errorf("docker compose was not asked to start the service:\n%s", calls)
	}
}

// #293: the sandbox API drives Docker for customer code, and the host's root daemon socket
// is root on the host. The service, its sandboxes and its images live on a rootless daemon;
// only the lookup of the emulator's VPC network asks the host's daemon.
func TestSandboxUpRunsTheServiceOnTheRootlessDaemon(t *testing.T) {
	h := newSandboxHost(t)

	_, stderr, err := h.run([]string{"LOOP_RUNTIME_VPC_ID=vpc-core", "SANDBOX_GATEWAY_PUBKEY=cHVibGlj", "FAKE_IMAGE_MISSING=1"}, "up")
	if err != nil {
		t.Fatalf("sandbox.sh up: %v\n%s", err, stderr)
	}
	for _, line := range strings.Split(strings.TrimSpace(h.file("daemons")), "\n") {
		daemon, call, _ := strings.Cut(line, " ")
		onHost := strings.HasPrefix(call, "network ") ||
			// the templates the host's daemon holds, copied across
			strings.HasPrefix(call, "images ") || strings.HasPrefix(call, "save ") ||
			// the leftovers of the service from before #293
			strings.HasPrefix(call, "ps -aq") || strings.HasPrefix(call, "volume rm")
		if !onHost && daemon != sandboxRootlessHost {
			t.Errorf("%q ran on %s, want the rootless daemon", call, daemon)
		}
		if strings.HasPrefix(call, "network ") && daemon != "host" {
			t.Errorf("%q ran on %s, want the host's daemon, where the emulator's networks are", call, daemon)
		}
	}
	if env := h.file("env"); !strings.Contains(env, "SANDBOX_DOCKER_SOCKET=/run/user/990/docker.sock\n") {
		t.Errorf("the compose env file does not name the rootless socket:\n%s", redactSandboxEnv(env))
	}

	raw, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "staging", "sandbox", "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	compose := string(raw)
	if strings.Contains(compose, "- /var/run/docker.sock:") {
		t.Error("the compose file mounts the host's root Docker socket")
	}
	if !strings.Contains(compose, "- ${SANDBOX_DOCKER_SOCKET:?}:/var/run/docker.sock") {
		t.Error("the compose file does not mount the rootless daemon's socket")
	}
}

func TestSandboxDownAlsoRemovesTheServiceFromTheRootDaemon(t *testing.T) {
	h := newSandboxHost(t)

	if _, stderr, err := h.run(nil, "down"); err != nil {
		t.Fatalf("sandbox.sh down: %v\n%s", err, stderr)
	}
	daemons := h.file("daemons")
	for _, want := range []string{
		sandboxRootlessHost + " ps -aq --filter label=loopsandbox.managed=true",
		"host ps -aq --filter label=loopsandbox.managed=true",
	} {
		if !strings.Contains(daemons, want) {
			t.Errorf("down did not run %q:\n%s", want, daemons)
		}
	}
}

// The registry refuses an anonymous pull, so the template images the host's daemon holds
// are copied to the rootless one, which would otherwise fail every template sandbox.
func TestSandboxUpCopiesTheTemplatesToTheRootlessDaemon(t *testing.T) {
	h := newSandboxHost(t)

	_, stderr, err := h.run([]string{"LOOP_RUNTIME_VPC_ID=vpc-core", "SANDBOX_GATEWAY_PUBKEY=cHVibGlj", "FAKE_IMAGE_MISSING=1"}, "up")
	if err != nil {
		t.Fatalf("sandbox.sh up: %v\n%s", err, stderr)
	}
	daemons := h.file("daemons")
	if !strings.Contains(daemons, "host save ghcr.io/getloopscale/loopsandbox:template-codex-1") ||
		!strings.Contains(daemons, sandboxRootlessHost+" load --quiet") {
		t.Errorf("the template was not copied from the host's daemon to the rootless one:\n%s", daemons)
	}
	if got := h.file("loaded"); got != "image-tar\n" {
		t.Errorf("the rootless daemon loaded %q, want the saved image", got)
	}
}

// The platform MCP server offers the sandbox tools through the same LoopSandbox API the
// console's gateway forwards to (#390).
func TestStagingGivesTheMCPServerTheSandboxURL(t *testing.T) {
	helmfile := readRepoFile(t, "infra", "helmfile", "core.helmfile.yaml.gotmpl")
	release := helmfile[strings.Index(helmfile, "- name: loop-runtime-mcp"):]
	release = release[:strings.Index(release, "\n\n")]
	if !regexp.MustCompile(`sandboxUrl:\s*\{\{\s*env "LOOP_RUNTIME_SANDBOX_API_URL"`).MatchString(release) {
		t.Errorf("the loop-runtime-mcp release does not set sandboxUrl from LOOP_RUNTIME_SANDBOX_API_URL:\n%s", release)
	}
}

// On a fresh cluster the MCP server's service-auth Secrets appear later in the chain, so a
// release that waits for ready pods times out and fails the rebuild (#411). It follows the
// console: no wait, installed after loop-runtime-api.
func TestTheMCPServerReleaseDoesNotWaitForSecretsMadeLater(t *testing.T) {
	helmfile := readRepoFile(t, "infra", "helmfile", "core.helmfile.yaml.gotmpl")
	release := helmfile[strings.Index(helmfile, "- name: loop-runtime-mcp"):]
	release = release[:strings.Index(release, "\n\n")]
	if !regexp.MustCompile(`(?m)^\s+wait: false$`).MatchString(release) {
		t.Errorf("the loop-runtime-mcp release waits for its pods:\n%s", release)
	}
	if !regexp.MustCompile(`(?m)^\s+needs:\n\s+- loop-runtime-system/loop-runtime-api$`).MatchString(release) {
		t.Errorf("the loop-runtime-mcp release does not need loop-runtime-api:\n%s", release)
	}
}

// A runner that hands its jobs a Docker daemon of their own sets DOCKER_HOST (heavy-run's
// HEAVY_RUN_DOCKER=1 does), and CI's runner does not. The script reads the host's daemon from
// the default socket, so the caller's DOCKER_HOST must not reach it: with it, the calls meant
// for the host went to the job's daemon and three tests failed on the head and the base alike.
func TestSandboxUpReadsTheHostsDaemonWhateverTheCallersDockerHost(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///run/heavy-docker/docker.sock")
	h := newSandboxHost(t)
	if _, stderr, err := h.run([]string{"LOOP_RUNTIME_VPC_ID=vpc-core", "SANDBOX_GATEWAY_PUBKEY=cHVibGlj", "FAKE_IMAGE_MISSING=1"}, "up"); err != nil {
		t.Fatalf("sandbox.sh up: %v\n%s", err, stderr)
	}
	for _, line := range strings.Split(strings.TrimSpace(h.file("daemons")), "\n") {
		if daemon, call, _ := strings.Cut(line, " "); strings.HasPrefix(call, "network ") && daemon != "host" {
			t.Errorf("%q ran on %s with the caller's DOCKER_HOST set, want the host's daemon", call, daemon)
		}
	}
}
