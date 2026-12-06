// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// infra/staging/registry-mirror.sh: the staging nodes ask a second registry for the
// platform images before they ask the one the charts name.
//
// The charts pull from ghcr.io. When the images of a commit are built somewhere else, the
// nodes are told to try that registry first, under the same image names, and to fall back
// to ghcr.io for what it does not have. Nothing in a chart changes, and a host without
// the mirror file is left alone.

package unit

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// mirrorHarness runs registry-mirror.sh with a `docker` that lists the given containers as
// the ones kind labels with a cluster (any other listing gets "aws-emulator" too) and writes what each `docker exec -i <node>` receives on stdin to <dir>/<node>.stdin,
// with the command line in <dir>/<node>.args.
type mirrorHarness struct {
	t    *testing.T
	dir  string
	file string
}

func newMirrorHarness(t *testing.T, containers ...string) *mirrorHarness {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := `#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  ps)
    [[ "$*" == *"--filter label=io.x-k8s.kind.cluster"* ]] || echo aws-emulator
    for name in ` + strings.Join(containers, " ") + `; do echo "$name"; done ;;
  exec)
    [[ "$2" == "-i" ]] || { echo "docker exec without -i" >&2; exit 1; }
    node="$3"; shift 3
    printf '%s\n' "$*" >"` + dir + `/$node.args"
    cat >"` + dir + `/$node.stdin" ;;
  *) echo "unexpected docker $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	return &mirrorHarness{t: t, dir: dir, file: filepath.Join(dir, "registry-mirror.json")}
}

func (h *mirrorHarness) run() (string, error) {
	h.t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "staging", "registry-mirror.sh"))
	cmd.Env = append(os.Environ(),
		"PATH="+filepath.Join(h.dir, "bin")+":"+os.Getenv("PATH"),
		"REGISTRY_MIRROR_FILE="+h.file,
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (h *mirrorHarness) written(node, suffix string) string {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(h.dir, node+suffix))
	if err != nil {
		return ""
	}
	return string(data)
}

func TestRegistryMirrorWritesTheHostsFileOfEveryStagingNode(t *testing.T) {
	h := newMirrorHarness(t,
		"eks-us-east-1-loop-runtime-staging-core-control-plane",
		"eks-us-east-1-loop-runtime-staging-core-i-00000000000000006",
	)
	mirror := `{"upstream": "ghcr.io", "mirror": "git.example.com", "username": "puller", "password": "mirror-secret"}`
	if err := os.WriteFile(h.file, []byte(mirror), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := h.run()

	if err != nil {
		t.Fatalf("registry-mirror.sh failed: %v\n%s", err, out)
	}
	basic := base64.StdEncoding.EncodeToString([]byte("puller:mirror-secret"))
	// The emulator names a worker after its instance id; pods run there, not on the
	// control plane, so a worker left out is every pull left out.
	for _, node := range []string{"eks-us-east-1-loop-runtime-staging-core-control-plane", "eks-us-east-1-loop-runtime-staging-core-i-00000000000000006"} {
		hosts := h.written(node, ".stdin")
		for _, want := range []string{
			`server = "https://ghcr.io"`,
			`[host."https://git.example.com"]`,
			`capabilities = ["pull", "resolve"]`,
			`Authorization = "Basic ` + basic + `"`,
		} {
			if !strings.Contains(hosts, want) {
				t.Errorf("%s: hosts.toml lacks %q:\n%s", node, want, hosts)
			}
		}
		if args := h.written(node, ".args"); !strings.Contains(args, "/etc/containerd/certs.d/ghcr.io/hosts.toml") {
			t.Errorf("%s: the file was not written under the certs.d of the upstream: %q", node, args)
		}
	}
	if h.written("aws-emulator", ".args") != "" {
		t.Error("a container that is not a staging node was configured")
	}
	if strings.Contains(out, "mirror-secret") || strings.Contains(out, basic) {
		t.Errorf("the mirror credential reached the output:\n%s", out)
	}
	for _, node := range []string{"eks-us-east-1-loop-runtime-staging-core-control-plane"} {
		if strings.Contains(h.written(node, ".args"), basic) {
			t.Error("the mirror credential reached a command line")
		}
	}
}

func TestRegistryMirrorLeavesTheNodesAloneWithoutTheMirrorFile(t *testing.T) {
	h := newMirrorHarness(t, "eks-us-east-1-loop-runtime-staging-core-control-plane")

	out, err := h.run()

	if err != nil {
		t.Fatalf("registry-mirror.sh failed: %v\n%s", err, out)
	}
	if h.written("eks-us-east-1-loop-runtime-staging-core-control-plane", ".args") != "" {
		t.Error("a node was configured with no mirror file on the host")
	}
}

func TestRegistryMirrorRefusesAMirrorFileWithoutAPassword(t *testing.T) {
	h := newMirrorHarness(t, "eks-us-east-1-loop-runtime-staging-core-control-plane")
	if err := os.WriteFile(h.file, []byte(`{"upstream": "ghcr.io", "mirror": "git.example.com", "username": "puller"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := h.run()

	if err == nil {
		t.Fatalf("registry-mirror.sh accepted a file without a password:\n%s", out)
	}
	if !strings.Contains(out, "password") {
		t.Errorf("the error does not name the missing key:\n%s", out)
	}
}

// The platform task applies the mirror before the helmfiles roll anything out, so the
// first pull of a new tag already has it.
func TestStagingPlatformTaskAppliesTheRegistryMirror(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	taskfile := string(data)
	mirror := strings.Index(taskfile, "bash infra/staging/registry-mirror.sh")
	seed := strings.Index(taskfile, "bash infra/helmfile/scripts/seed-aws-platform-secret.sh")
	if mirror < 0 {
		t.Fatal("taskfiles/staging.yml never runs infra/staging/registry-mirror.sh")
	}
	if seed < 0 || mirror > seed {
		t.Error("the mirror must be applied before the platform is seeded and synced")
	}
}

func TestRegistryMirrorFailsWhenItFindsNoNode(t *testing.T) {
	h := newMirrorHarness(t)
	mirror := `{"upstream": "ghcr.io", "mirror": "git.example.com", "username": "puller", "password": "mirror-secret"}`
	if err := os.WriteFile(h.file, []byte(mirror), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := h.run()

	if err == nil {
		t.Fatalf("registry-mirror.sh reported success with no node configured:\n%s", out)
	}
}
