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

// kindHost runs script with infra/tests/kind/operator-apply/host.sh sourced, the stubs in bin first
// on PATH and each stub's calls appended to the file calls.
func kindHost(t *testing.T, bin, script string, env ...string) (string, int) {
	t.Helper()
	host := filepath.Join(repoRoot(), "infra", "tests", "kind", "operator-apply", "host.sh")
	cmd := exec.Command("bash", "-c", "set -euo pipefail; source \"$1\"; "+script, "kind-host", host)
	cmd.Env = append(os.Environ(), append([]string{"PATH=" + bin + ":" + os.Getenv("PATH")}, env...)...)
	return exitOf(t, cmd)
}

func kindHostStubs(t *testing.T, uid string) (string, string) {
	t.Helper()
	bin := t.TempDir()
	calls := filepath.Join(t.TempDir(), "calls")
	record := "echo \"$(basename \"$0\") $*\" >> " + calls + "\n"
	writeStub(t, bin, "id", "[ \"$1\" = -u ] && echo "+uid+"\n")
	writeStub(t, bin, "sudo", record+"exec \"$@\"\n")
	writeStub(t, bin, "rm", record)
	writeStub(t, bin, "ip", record)
	writeStub(t, bin, "docker", record+"[ \"$1\" != inspect ] || echo kindest/node:v1.34.11@sha256:44e2\n")
	return bin, calls
}

func kindHostCalls(t *testing.T, calls string) string {
	t.Helper()
	b, err := os.ReadFile(calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// A heavy-run job is root and has no sudo; a GitHub runner is a user with sudo. as_root runs the
// command itself as root, and through sudo otherwise.
func TestTheKindInstallRunsAsRootWithoutSudoWhenItIsRoot(t *testing.T) {
	bin, calls := kindHostStubs(t, "0")
	if out, code := kindHost(t, bin, "as_root rm -rf /tmp/x"); code != 0 {
		t.Fatalf("as_root exited %d:\n%s", code, out)
	}
	if got := kindHostCalls(t, calls); got != "rm -rf /tmp/x\n" {
		t.Errorf("as root, as_root runs the command without sudo; calls:\n%s", got)
	}
	bin, calls = kindHostStubs(t, "1001")
	if out, code := kindHost(t, bin, "as_root rm -rf /tmp/x"); code != 0 {
		t.Fatalf("as_root exited %d:\n%s", code, out)
	}
	if got := kindHostCalls(t, calls); !strings.HasPrefix(got, "sudo rm -rf /tmp/x\n") {
		t.Errorf("as a user, as_root runs the command through sudo; calls:\n%s", got)
	}
}

// The pod range is routed through the node from a container of the node's own image on the host's
// network with NET_ADMIN alone: neither the ip binary nor NET_ADMIN of the caller is needed, which
// a heavy-run job has neither of, and on a runner the route lands in the same namespace as before.
func TestTheKindInstallRoutesThePodRangeFromAContainerOfTheNodeImage(t *testing.T) {
	bin, calls := kindHostStubs(t, "1001")
	if out, code := kindHost(t, bin, "route_pod_range 10.244.0.0/24 172.18.0.2 operator-apply-control-plane"); code != 0 {
		t.Fatalf("route_pod_range exited %d:\n%s", code, out)
	}
	got := kindHostCalls(t, calls)
	want := "docker run --rm --network host --cap-drop ALL --cap-add NET_ADMIN --entrypoint ip kindest/node:v1.34.11@sha256:44e2 route add 10.244.0.0/24 via 172.18.0.2\n"
	if !strings.Contains(got, "docker inspect -f {{.Config.Image}} operator-apply-control-plane\n") || !strings.HasSuffix(got, want) {
		t.Errorf("the route is not added from the node's image with NET_ADMIN alone; calls:\n%s", got)
	}
	for _, line := range strings.Split(strings.TrimSpace(got), "\n") {
		if strings.HasPrefix(line, "ip ") || strings.HasPrefix(line, "sudo ") || strings.Contains(line, "--privileged") {
			t.Errorf("route_pod_range called %q", line)
		}
	}
}

// The tests read KIND_BACKEND_IMAGE: install.sh prints it and appends it to KIND_ENV_FILE when set,
// else to GITHUB_ENV in Actions, so a caller outside Actions names its own file.
func TestTheKindInstallHandsTheBackendImageToKindEnvFileOrGitHubEnv(t *testing.T) {
	bin, _ := kindHostStubs(t, "0")
	dir := t.TempDir()
	own, gh := filepath.Join(dir, "kind.env"), filepath.Join(dir, "github.env")
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
	out, code := kindHost(t, bin, "kind_env KIND_BACKEND_IMAGE localhost/b:1", "KIND_ENV_FILE="+own, "GITHUB_ENV="+gh)
	if code != 0 || !strings.Contains(out, "KIND_BACKEND_IMAGE=localhost/b:1") || read(own) != "KIND_BACKEND_IMAGE=localhost/b:1\n" || read(gh) != "" {
		t.Errorf("with KIND_ENV_FILE the variable goes there alone (exit %d, out %q, file %q, GITHUB_ENV %q)", code, out, read(own), read(gh))
	}
	out, code = kindHost(t, bin, "kind_env KIND_BACKEND_IMAGE localhost/b:2", "KIND_ENV_FILE=", "GITHUB_ENV="+gh)
	if code != 0 || read(gh) != "KIND_BACKEND_IMAGE=localhost/b:2\n" {
		t.Errorf("in Actions the variable goes to GITHUB_ENV (exit %d, out %q, GITHUB_ENV %q)", code, out, read(gh))
	}
	out, code = kindHost(t, bin, "kind_env KIND_BACKEND_IMAGE localhost/b:3", "KIND_ENV_FILE=", "GITHUB_ENV=")
	if code != 0 || !strings.Contains(out, "KIND_BACKEND_IMAGE=localhost/b:3") {
		t.Errorf("with neither file the variable is printed (exit %d, out %q)", code, out)
	}
}
