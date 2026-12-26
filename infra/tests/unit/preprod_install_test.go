// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// preprodInstall runs infra/preprod/install.sh in a tree where every script it calls only writes
// down its name and arguments. env adds to the environment of the run and its stand-ins.
func preprodInstall(t *testing.T, phase string, env ...string) (calls []string, output string, err error) {
	t.Helper()
	root, log := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	write := func(path, body string) {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("#!/usr/bin/env bash\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script, readErr := os.ReadFile(filepath.Join(repoRoot(), "infra", "preprod", "install.sh"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	write("infra/preprod/install.sh", string(script))
	for _, path := range []string{
		"infra/preprod/sync.sh", "infra/preprod/preflight.sh", "infra/preprod/openbao-init.sh", "infra/preprod/openbao-ready.sh", "infra/staging/platform-issued-keys.sh", "infra/staging/rollout-check.sh", "infra/staging/keda-http-addon-crd-check.sh",
		"infra/helmfile/scripts/seed-aws-platform-secret.sh", "infra/helmfile/scripts/seed-aws-cosign-key.sh",
		"infra/helmfile/scripts/bootstrap-aws-clusters.sh",
	} {
		write(path, `call="$(basename "$0")${*:+ $*}"
echo "$call" >> "$CALLS"
[[ "$call" != "sync.sh core" ]] || echo "keys ${LOOP_RUNTIME_SERVICE_AUTH_ED25519_PUBLIC_KEY:-} ${LOOP_RUNTIME_SERVICE_AUTH_MCP_ED25519_PUBLIC_KEY:-}" >> "$CALLS"
[[ "$call" != platform-issued-keys.sh* ]] || echo "issued $(stat -c %a "$PLATFORM_ISSUED_KEYS_FILE") $(cat "$PLATFORM_ISSUED_KEYS_FILE")" >> "$CALLS"
[[ "$call" != "${FAILS:-}" ]]
`)
	}
	write("bin/aws", `case "$*" in
  *get-secret-value*platform-issued-keys*)
    [[ -z "${NO_ISSUED_KEYS:-}" ]] || { echo "An error occurred (${NO_ISSUED_KEYS}) when calling GetSecretValue" >&2; exit 254; }
    echo issued-keys ;;
  *get-secret-value*) echo "${PLATFORM_SECRET_VALUE:-{\"service-auth-ed25519-public-key\":\"console-key\",\"service-auth-mcp-ed25519-public-key\":\"mcp-key\"\}}" ;;
esac
`)
	// The tools only the stubbed scripts use: the install checks they exist before it starts.
	for _, tool := range []string{"helm", "helmfile", "cosign", "go", "yq", "openssl", "python3"} {
		write("bin/"+tool, "exit 0\n")
	}
	write("bin/kubectl", `case "$*" in
  *"apply -f infra/preprod/diagnose-rbac"*) echo "rbac $2 ${5##*/}" >> "$CALLS" ;;
  *"apply -f -"*) cat >/dev/null ;;
  *"apply --server-side"*) echo "crds $2" >> "$CALLS" ;;
  *"health/ready"*) echo "api ready?" >> "$CALLS"; [[ -z "${NOT_READY:-}" ]] ;;
esac
`)
	cmd := exec.Command("bash", filepath.Join(root, "infra", "preprod", "install.sh"))
	cmd.Args = append(cmd.Args, strings.Fields(phase)...)
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(root, "bin")+":"+os.Getenv("PATH"), "CALLS="+log,
		"INSTALL_READY_ATTEMPTS=2", "INSTALL_READY_PAUSE_SECONDS=0")
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	if b, readErr := os.ReadFile(log); readErr == nil {
		calls = strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	return calls, string(out), err
}

// Every step reads what an earlier one wrote: the syncs read the seeded secrets and the CRDs,
// the platform reads OpenBao's AppRole, and the seeds of the API need it connected and ready.
func TestPreprodInstallRunsEachStepAfterWhatItReads(t *testing.T) {
	calls, out, err := preprodInstall(t, "platform")
	if err != nil {
		t.Fatalf("install.sh: %v\n%s", err, out)
	}
	want := []string{
		"preflight.sh platform",
		"openbao-ready.sh",
		"seed-aws-platform-secret.sh loop-runtime/preprod/platform",
		"platform-issued-keys.sh loop-runtime/preprod/platform", "issued 600 issued-keys",
		"seed-aws-cosign-key.sh loop-runtime/preprod/cosign-signing-key",
		"bootstrap-aws-clusters.sh pre-core",
		"crds core", "crds build", "crds cell-0", "crds cell-1", "crds secrets",
		"sync.sh secrets",
		"openbao-ready.sh",
		"sync.sh core", "keys console-key mcp-key",
		"sync.sh build", "sync.sh cell-0", "sync.sh cell-1",
		"rbac core diagnose-rbac.yaml", "rbac build diagnose-rbac.yaml", "rbac cell-0 diagnose-rbac.yaml", "rbac cell-1 diagnose-rbac.yaml",
		"rbac core diagnose-rbac-core.yaml",
		"sync.sh middlewares",
		"bootstrap-aws-clusters.sh post-core",
		"api ready?",
		"bootstrap-aws-clusters.sh broker-tokens",
		"bootstrap-aws-clusters.sh data-plane-keys",
		"rollout-check.sh core build cell-0 cell-1 secrets",
		"keda-http-addon-crd-check.sh cell-0 cell-1",
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("steps:\n  %s\nwant:\n  %s", strings.Join(calls, "\n  "), strings.Join(want, "\n  "))
	}
}

// The vault alone, before its initialisation, which is never a step of this script: whoever
// runs the install must not get the recovery keys. It needs the CRDs of its cluster and nothing
// of the platform.
func TestPreprodInstallsOpenBaoApartFromThePlatform(t *testing.T) {
	calls, out, err := preprodInstall(t, "openbao")
	if err != nil {
		t.Fatalf("install.sh openbao: %v\n%s", err, out)
	}
	if want := []string{"preflight.sh openbao", "crds secrets", "sync.sh secrets"}; !slices.Equal(calls, want) {
		t.Errorf("steps = %q, want %q", calls, want)
	}
}

// Without keys of a third party the platform still installs; a read that fails is not their absence.
func TestPreprodInstallGoesOnWithoutThirdPartyKeys(t *testing.T) {
	calls, out, err := preprodInstall(t, "platform", "NO_ISSUED_KEYS=ResourceNotFoundException")
	if err != nil || slices.Contains(calls, "platform-issued-keys.sh loop-runtime/preprod/platform") {
		t.Errorf("err = %v, steps = %q\n%s", err, calls, out)
	}
	if _, out, err := preprodInstall(t, "platform", "NO_ISSUED_KEYS=AccessDeniedException"); err == nil {
		t.Errorf("a refused read passed for no keys:\n%s", out)
	}
}

func TestPreprodInstallStopsAtTheFirstFailure(t *testing.T) {
	for name, tc := range map[string]struct{ env, last, says string }{
		"the preflight fails":        {"FAILS=preflight.sh platform", "preflight.sh platform", ""},
		"no service-auth keys":       {"PLATFORM_SECRET_VALUE={}", "seed-aws-cosign-key.sh loop-runtime/preprod/cosign-signing-key", "service-auth"},
		"OpenBao is not initialised": {"FAILS=openbao-ready.sh", "openbao-ready.sh", ""},
		"the API never gets ready":   {"NOT_READY=1", "api ready?", "not ready"},
	} {
		t.Run(name, func(t *testing.T) {
			calls, out, err := preprodInstall(t, "platform", tc.env)
			if err == nil {
				t.Fatalf("install.sh went on after %s", name)
			}
			last := ""
			if len(calls) > 0 {
				last = calls[len(calls)-1]
			}
			if last != tc.last {
				t.Errorf("last step = %q, want %q", last, tc.last)
			}
			if !strings.Contains(out, tc.says) {
				t.Errorf("the output does not say %q:\n%s", tc.says, out)
			}
		})
	}
}

// install.sh platform --stage <name> runs one stage alone, so a pipeline can give each stage a
// job of its own and retry only the one that failed (B8). Without --stage it runs them all.
func TestPreprodInstallRunsOneStageAlone(t *testing.T) {
	for stage, want := range map[string][]string{
		"secrets": {
			"preflight.sh platform", "openbao-ready.sh",
			"seed-aws-platform-secret.sh loop-runtime/preprod/platform",
			"platform-issued-keys.sh loop-runtime/preprod/platform", "issued 600 issued-keys",
			"seed-aws-cosign-key.sh loop-runtime/preprod/cosign-signing-key",
			"bootstrap-aws-clusters.sh pre-core",
			"crds core", "crds build", "crds cell-0", "crds cell-1", "crds secrets",
			"sync.sh secrets", "openbao-ready.sh",
		},
		"core":   {"preflight.sh platform", "sync.sh core", "keys console-key mcp-key"},
		"build":  {"preflight.sh platform", "sync.sh build"},
		"cell-0": {"preflight.sh platform", "sync.sh cell-0"},
		"cell-1": {"preflight.sh platform", "sync.sh cell-1"},
		"middlewares": {
			"preflight.sh platform",
			"rbac core diagnose-rbac.yaml", "rbac build diagnose-rbac.yaml", "rbac cell-0 diagnose-rbac.yaml", "rbac cell-1 diagnose-rbac.yaml",
			"rbac core diagnose-rbac-core.yaml",
			"sync.sh middlewares", "bootstrap-aws-clusters.sh post-core", "api ready?",
			"bootstrap-aws-clusters.sh broker-tokens", "bootstrap-aws-clusters.sh data-plane-keys",
		},
		"verify": {"preflight.sh platform", "rollout-check.sh core build cell-0 cell-1 secrets", "keda-http-addon-crd-check.sh cell-0 cell-1"},
	} {
		calls, out, err := preprodInstall(t, "platform --stage "+stage)
		if err != nil {
			t.Errorf("install.sh platform --stage %s: %v\n%s", stage, err, out)
			continue
		}
		if !slices.Equal(calls, want) {
			t.Errorf("--stage %s steps:\n  %s\nwant:\n  %s", stage, strings.Join(calls, "\n  "), strings.Join(want, "\n  "))
		}
	}
}

func TestPreprodInstallRefusesAnUnknownStage(t *testing.T) {
	for _, args := range []string{"platform --stage everything", "platform --stage", "openbao --stage core"} {
		calls, out, err := preprodInstall(t, args)
		if err == nil || len(calls) > 0 && calls[0] != "" {
			t.Errorf("install.sh %s: err = %v, steps = %q; want a refusal before any step\n%s", args, err, calls, out)
		}
	}
}

// Under pipefail, a pipe into grep -q fails when the producer still writes after the match:
// grep exits, the producer's next write gets SIGPIPE and the pipeline returns 141. bash's
// printf writes one line at a time, so on a loaded machine grep can match `core` and exit
// before the stages after it are written. The printf here writes 200,000 lines after the
// stages, more than a pipe holds, so it always has something left to write.
func TestPreprodInstallTakesAStageWhateverIsWrittenAfterIt(t *testing.T) {
	longer := `BASH_FUNC_printf%%=() { builtin printf "$@"; [[ $1 != '%s\n' ]] || builtin printf 'after-the-stages-%s\n' $(seq 200000); }`
	calls, out, err := preprodInstall(t, "platform --stage core", longer)
	if err != nil {
		t.Fatalf("install.sh platform --stage core: %v\n%s", err, out)
	}
	if want := []string{"preflight.sh platform", "sync.sh core", "keys console-key mcp-key"}; !slices.Equal(calls, want) {
		t.Errorf("steps = %q, want %q", calls, want)
	}
}

// The stage is a name, not a pattern: `c.re` is no stage, even though it matches core.
func TestPreprodInstallRefusesAStageThatOnlyMatchesOneAsAPattern(t *testing.T) {
	calls, out, err := preprodInstall(t, "platform --stage c.re")
	if err == nil || len(calls) > 0 && calls[0] != "" {
		t.Errorf("install.sh platform --stage c.re: err = %v, steps = %q; want a refusal before any step\n%s", err, calls, out)
	}
}
