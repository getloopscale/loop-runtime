// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// infra/staging/node-journald.sh: the journal of each staging node is capped, because it
// lives in a tmpfs and what it keeps is host memory. On 2026-12-11 the eleven node
// journals held 3.3 GB of the host's 31 GB and grew by 0.2 GB an hour.

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// journaldHarness runs node-journald.sh with a `docker` that lists the given containers as
// kind nodes (any other listing gets "aws-emulator" too) and runs each `docker exec -i
// <node> sh -c <cmd>` on this machine, with the node's /etc/systemd under <dir>/<node> and a
// `systemctl` and `journalctl` that append their arguments to <dir>/<node>.calls.
type journaldHarness struct {
	t   *testing.T
	dir string
}

func newJournaldHarness(t *testing.T, containers ...string) *journaldHarness {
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
    node="$3"
    [[ "$4 $5" == "sh -c" ]] || { echo "docker exec not through sh -c" >&2; exit 1; }
    cmd="${6//\/etc\/systemd/` + dir + `/$node/etc/systemd}"
    NODE="$node" sh -c "$cmd" ;;
  *) echo "unexpected docker $*" >&2; exit 1 ;;
esac
`
	recorder := `#!/usr/bin/env bash
echo "$(basename "$0") $*" >>"` + dir + `/$NODE.calls"
`
	for name, body := range map[string]string{"docker": fake, "systemctl": recorder, "journalctl": recorder} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return &journaldHarness{t: t, dir: dir}
}

func (h *journaldHarness) run(env ...string) (string, error) {
	h.t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "staging", "node-journald.sh"))
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(h.dir, "bin")+":"+os.Getenv("PATH"))
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (h *journaldHarness) read(parts ...string) string {
	data, err := os.ReadFile(filepath.Join(append([]string{h.dir}, parts...)...))
	if err != nil {
		return ""
	}
	return string(data)
}

const (
	journaldControlPlane = "eks-us-east-1-loop-runtime-staging-core-control-plane"
	journaldWorker       = "eks-us-east-1-loop-runtime-staging-core-i-00000000000000006"
)

func TestNodeJournaldCapsTheJournalOfEveryStagingNode(t *testing.T) {
	h := newJournaldHarness(t, journaldControlPlane, journaldWorker)

	out, err := h.run()

	if err != nil {
		t.Fatalf("node-journald.sh failed: %v\n%s", err, out)
	}
	for _, node := range []string{journaldControlPlane, journaldWorker} {
		conf := h.read(node, "etc", "systemd", "journald.conf.d", "staging-memory.conf")
		if !regexp.MustCompile(`(?m)^\[Journal\]$`).MatchString(conf) ||
			!regexp.MustCompile(`(?m)^RuntimeMaxUse=64M$`).MatchString(conf) {
			t.Errorf("%s: the drop-in does not cap the runtime journal at 64M:\n%s", node, conf)
		}
		calls := h.read(node + ".calls")
		if !strings.Contains(calls, "systemctl restart systemd-journald") {
			t.Errorf("%s: journald was not restarted, so the cap waits for the next boot:\n%s", node, calls)
		}
		if !strings.Contains(calls, "journalctl --rotate --vacuum-size=64M") {
			t.Errorf("%s: the journal was not cut to the cap:\n%s", node, calls)
		}
	}
	if _, err := os.Stat(filepath.Join(h.dir, "aws-emulator")); err == nil {
		t.Error("a container that is not a staging node was configured")
	}
	if !strings.Contains(out, "on 2 nodes (2 changed)") {
		t.Errorf("the summary does not count the nodes:\n%s", out)
	}
}

// The deploy runs this every minute: a node whose cap is already in place keeps its
// journald running.
func TestNodeJournaldLeavesACappedNodeAlone(t *testing.T) {
	h := newJournaldHarness(t, journaldWorker)
	if out, err := h.run(); err != nil {
		t.Fatalf("first run failed: %v\n%s", err, out)
	}
	if err := os.Remove(filepath.Join(h.dir, journaldWorker+".calls")); err != nil {
		t.Fatal(err)
	}

	out, err := h.run()

	if err != nil {
		t.Fatalf("second run failed: %v\n%s", err, out)
	}
	if calls := h.read(journaldWorker + ".calls"); calls != "" {
		t.Errorf("journald was touched on a node whose cap did not change:\n%s", calls)
	}
	if !strings.Contains(out, "(0 changed)") {
		t.Errorf("the summary counts an unchanged node as changed:\n%s", out)
	}
}

func TestNodeJournaldFailsWhenNoNodeIsFound(t *testing.T) {
	h := newJournaldHarness(t)

	out, err := h.run()

	if err == nil {
		t.Fatalf("a run that capped no node passed:\n%s", out)
	}
}

func TestNodeJournaldRefusesACapThatIsNotASize(t *testing.T) {
	h := newJournaldHarness(t, journaldWorker)

	out, err := h.run("NODE_JOURNALD_RUNTIME_MAX_USE=lots")

	if err == nil {
		t.Fatalf("a cap of %q was accepted:\n%s", "lots", out)
	}
	if h.read(journaldWorker, "etc", "systemd", "journald.conf.d", "staging-memory.conf") != "" {
		t.Error("a drop-in was written with a cap that is not a size")
	}
}

// A rebuild creates the nodes again, so the cap is applied with every deploy, in the task
// that logs helm in to the chart mirror.
func TestStagingPlatformTaskCapsTheNodeJournals(t *testing.T) {
	task := readRepoFile(t, "taskfiles", "staging.yml")
	mirror := strings.Index(task, "bash infra/staging/chart-mirror.sh login")
	journald := strings.Index(task, "bash infra/staging/node-journald.sh")
	if journald < 0 {
		t.Fatal("taskfiles/staging.yml never runs infra/staging/node-journald.sh")
	}
	if mirror < 0 {
		t.Fatal("taskfiles/staging.yml no longer runs infra/staging/chart-mirror.sh login")
	}
	between := task[min(mirror, journald):max(mirror, journald)]
	if regexp.MustCompile(`(?m)^  [a-z][a-z0-9:_-]*:$`).MatchString(between) {
		t.Error("node-journald.sh does not run in the task that configures the nodes with every deploy")
	}
}
