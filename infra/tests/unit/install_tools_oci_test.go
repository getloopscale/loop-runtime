// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A tool the pipeline builds from its upstream's source (infra/tools/source-builds.lock) is
// published to GHCR as an OCI artifact, signed keyless by tool-builds.yml. install-tools.sh takes
// it by digest, and installs it only once cosign has verified that signature for that workflow and
// GitHub's OIDC issuer and the binary has the lock's sha256.

const (
	toolBuildsIdentity = "https://github.com/getloopscale/loop-runtime/.github/workflows/tool-builds.yml@refs/heads/develop"
	githubOIDCIssuer   = "https://token.actions.githubusercontent.com"
)

// ociStubs puts fake cosign and oras first on PATH. cosign verify succeeds unless COSIGN_UNSIGNED
// is set, and records its arguments. oras pull writes $ORAS_CONTENT into --output as $ORAS_FILE.
func ociStubs(t *testing.T) (env []string, calls string) {
	t.Helper()
	bin := t.TempDir()
	calls = filepath.Join(bin, "calls")
	cosign := `#!/bin/sh
echo "cosign $*" >> "` + calls + `"
if [ -n "$COSIGN_UNSIGNED" ]; then echo "Error: no signatures found" >&2; exit 1; fi
`
	oras := `#!/bin/sh
echo "oras $*" >> "` + calls + `"
[ "$1" = pull ] || exit 2
shift
while [ $# -gt 1 ]; do case "$1" in --output) out=$2; shift ;; esac; shift; done
mkdir -p "$out" && cp "$ORAS_CONTENT" "$out/$ORAS_FILE"
`
	for name, body := range map[string]string{"cosign": cosign, "oras": oras} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return []string{"PATH=" + bin + ":" + os.Getenv("PATH")}, calls
}

func ociLock(t *testing.T, binary []byte, extra string) (lock string, env []string, calls, ref string) {
	t.Helper()
	env, calls = ociStubs(t)
	content := filepath.Join(t.TempDir(), "content")
	if err := os.WriteFile(content, binary, 0o644); err != nil {
		t.Fatal(err)
	}
	env = append(env, "ORAS_CONTENT="+content, "ORAS_FILE=task")
	ref = "ghcr.io/getloopscale/loopruntime-tools-task@sha256:" + strings.Repeat("b", 64)
	lock = "task\t3.55.0\tlinux/amd64\t" + sha256Hex([]byte("#!/bin/sh\necho task\n")) + "\toci://" + ref + "\toci:task\n" + extra
	return lock, env, calls, ref
}

func TestInstallToolsInstallsAVerifiedOCIArtifact(t *testing.T) {
	lock, env, calls, ref := ociLock(t, []byte("#!/bin/sh\necho task\n"), "")
	dest, out, err := installTools(t, lock, env, "linux/amd64")
	if err != nil {
		t.Fatalf("install-tools.sh: %v\n%s", err, out)
	}
	got, err := os.ReadFile(filepath.Join(dest, "task"))
	if err != nil || string(got) != "#!/bin/sh\necho task\n" {
		t.Fatalf("task is not the artifact's binary: %q, %v", got, err)
	}
	log, _ := os.ReadFile(calls)
	verify := "cosign verify --certificate-identity " + toolBuildsIdentity + " --certificate-oidc-issuer " + githubOIDCIssuer + " " + ref
	if !strings.Contains(string(log), verify) {
		t.Errorf("the signature is not verified for tool-builds.yml on develop and GitHub's issuer; calls:\n%s", log)
	}
	if !strings.Contains(string(log), "oras pull") || !strings.Contains(string(log), ref) {
		t.Errorf("the artifact is not pulled by its digest; calls:\n%s", log)
	}
	if strings.Index(string(log), "cosign verify") > strings.Index(string(log), "oras pull") {
		t.Errorf("the artifact is pulled before its signature is verified; calls:\n%s", log)
	}
}

// An artifact without the workflow's signature stops everything: no tool of the lock is installed.
func TestInstallToolsRefusesAnUnsignedOCIArtifact(t *testing.T) {
	plain := []byte("plain")
	base, tlsEnv := toolsServer(t, map[string][]byte{"/plain": plain})
	lock, env, calls, _ := ociLock(t, []byte("#!/bin/sh\necho task\n"), "plain\t1.0.0\tlinux/amd64\t"+sha256Hex(plain)+"\t"+base+"/plain\t-\n")
	env = append(append(env, tlsEnv...), "COSIGN_UNSIGNED=1")
	dest, out, err := installTools(t, lock, env, "linux/amd64")
	if err == nil {
		t.Fatalf("install-tools.sh installed an artifact whose signature did not verify:\n%s", out)
	}
	if !strings.Contains(out, "task 3.55.0") || !strings.Contains(out, "signature") {
		t.Errorf("the failure must name the tool, its version and the signature, got:\n%s", out)
	}
	if log, _ := os.ReadFile(calls); strings.Contains(string(log), "oras pull") {
		t.Errorf("an artifact whose signature did not verify was pulled; calls:\n%s", log)
	}
	if entries, _ := os.ReadDir(dest); len(entries) > 0 {
		t.Errorf("installed %d tools after a failed signature check", len(entries))
	}
}

// The digest names other content than the lock pins: the binary's sha256 differs, nothing installs.
func TestInstallToolsRefusesAnOCIArtifactWithAnotherSha256(t *testing.T) {
	lock, env, _, _ := ociLock(t, []byte("#!/bin/sh\necho other\n"), "")
	dest, out, err := installTools(t, lock, env, "linux/amd64")
	if err == nil {
		t.Fatalf("install-tools.sh installed an artifact with another sha256:\n%s", out)
	}
	if !strings.Contains(out, "task 3.55.0") || !strings.Contains(out, "sha256") {
		t.Errorf("the failure must name the tool, its version and the hash, got:\n%s", out)
	}
	if entries, _ := os.ReadDir(dest); len(entries) > 0 {
		t.Errorf("installed %d tools after a failed check", len(entries))
	}
}

func TestInstallToolsRefusesAnOCILineItCannotTrust(t *testing.T) {
	sum := strings.Repeat("a", 64)
	for name, line := range map[string]string{
		"tag, not digest":     "task\t3.55.0\tlinux/amd64\t" + sum + "\toci://ghcr.io/getloopscale/loopruntime-tools-task:3.55.0\toci:task",
		"short digest":        "task\t3.55.0\tlinux/amd64\t" + sum + "\toci://ghcr.io/getloopscale/loopruntime-tools-task@sha256:abc\toci:task",
		"another registry":    "task\t3.55.0\tlinux/amd64\t" + sum + "\toci://docker.io/someone/task@sha256:" + sum + "\toci:task",
		"oci unpack on https": "task\t3.55.0\tlinux/amd64\t" + sum + "\thttps://example.test/task\toci:task",
		"oci without a file":  "task\t3.55.0\tlinux/amd64\t" + sum + "\toci://ghcr.io/getloopscale/loopruntime-tools-task@sha256:" + sum + "\toci:",
		"oci with tar unpack": "task\t3.55.0\tlinux/amd64\t" + sum + "\toci://ghcr.io/getloopscale/loopruntime-tools-task@sha256:" + sum + "\ttar.gz:task",
	} {
		t.Run(name, func(t *testing.T) {
			env, _ := ociStubs(t)
			if _, out, err := installTools(t, line+"\n", env, "linux/amd64"); err == nil {
				t.Errorf("install-tools.sh accepted the lock:\n%s", out)
			}
		})
	}
}

// Without cosign on PATH or in the same lock, nothing can verify the artifact: install-tools.sh
// stops before any download.
func TestInstallToolsNeedsCosignForAnOCIArtifact(t *testing.T) {
	bin := t.TempDir()
	for _, tool := range []string{"bash", "curl", "sha256sum", "cut", "cat", "mktemp", "rm", "mkdir", "install", "tar", "printf"} {
		path, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s not found", tool)
		}
		if err := os.Symlink(path, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	sum := strings.Repeat("a", 64)
	lock := "task\t3.55.0\tlinux/amd64\t" + sum + "\toci://ghcr.io/getloopscale/loopruntime-tools-task@sha256:" + sum + "\toci:task\n"
	_, out, err := installTools(t, lock, []string{"PATH=" + bin}, "linux/amd64")
	if err == nil || !strings.Contains(out, "cosign") {
		t.Fatalf("install-tools.sh must stop and name cosign when it cannot verify, got %v:\n%s", err, out)
	}
}
