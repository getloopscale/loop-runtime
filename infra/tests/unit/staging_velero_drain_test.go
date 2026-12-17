// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The nightly rebuild starts at 06:00 UTC, the minute the 6-hourly Velero schedules of the
// core cluster fire. `staging:down` stopped the emulator, whose S3 holds the backups, while
// those backups ran: on 2026-12-17 the argocd, crds and secrets backups failed at 06:01 and
// LoopRuntimeVeleroBackupFailing fired for six hours. Before the emulator stops, `down`
// pauses every schedule of the core cluster and waits, bounded, for the backups in flight.

// fakeVeleroKubectl answers as kubectl would for the core cluster described under dir:
//
//	<dir>/unreachable    present: every call fails as an unreachable API server does
//	<dir>/schedules      what `get schedules.velero.io -o name` prints
//	<dir>/backups.<n>    what the n-th `get backups.velero.io` prints ("<name> <phase>" lines)
//	<dir>/backups.final  what every later one prints
//
// Every call is appended, one line of arguments each, to <dir>/calls, and the kubeconfig
// and emulator it was given to <dir>/environments.
const fakeVeleroKubectl = `#!/usr/bin/env bash
dir="$FAKE_KUBE_DIR"
echo "$*" >> "$dir/calls"
echo "KUBECONFIG=$KUBECONFIG AWS_CONFIG_FILE=$AWS_CONFIG_FILE AWS_ENDPOINT_URL=$AWS_ENDPOINT_URL" >> "$dir/environments"
if [[ -e "$dir/unreachable" ]]; then
  echo "Unable to connect to the server: dial tcp 10.0.0.10:443: connect: connection refused" >&2
  exit 1
fi
case " $* " in
  *" get schedules.velero.io "*) cat "$dir/schedules" ;;
  *" patch schedules.velero.io "*)
    name=$(sed -E 's|.* patch schedules.velero.io ([^ ]+).*|\1|' <<<"$*")
    echo "schedule.velero.io/$name patched" ;;
  *" get backups.velero.io "*)
    n=$(( $(cat "$dir/polls" 2>/dev/null || echo 0) + 1 ))
    echo "$n" > "$dir/polls"
    if [[ -e "$dir/backups.$n" ]]; then cat "$dir/backups.$n"; else cat "$dir/backups.final"; fi ;;
  *) echo "fake kubectl: unexpected $*" >&2; exit 2 ;;
esac
`

type veleroDrainHarness struct {
	t   *testing.T
	dir string
}

func newVeleroDrainHarness(t *testing.T) *veleroDrainHarness {
	t.Helper()
	h := &veleroDrainHarness{t: t, dir: t.TempDir()}
	h.write("bin/kubectl", fakeVeleroKubectl)
	if err := os.Chmod(filepath.Join(h.dir, "bin/kubectl"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.write("schedules", "schedule.velero.io/velero-loop-runtime-crds-backup\nschedule.velero.io/velero-loop-runtime-secrets-backup\n")
	h.write("backups.final", "")
	return h
}

func (h *veleroDrainHarness) write(path, content string) {
	h.t.Helper()
	full := filepath.Join(h.dir, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *veleroDrainHarness) run(timeout string) (string, error) {
	h.t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/velero-drain.sh"))
	var inherited []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "KUBECONFIG=") && !strings.HasPrefix(kv, "AWS_") {
			inherited = append(inherited, kv)
		}
	}
	cmd.Env = append(inherited,
		"PATH="+filepath.Join(h.dir, "bin")+":"+os.Getenv("PATH"),
		"FAKE_KUBE_DIR="+h.dir,
		"VELERO_DRAIN_TIMEOUT_SECONDS="+timeout,
		"VELERO_DRAIN_POLL_SECONDS=1",
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (h *veleroDrainHarness) calls() []string {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(h.dir, "calls"))
	if err != nil {
		h.t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (h *veleroDrainHarness) callsWith(fragment string) []string {
	var matched []string
	for _, call := range h.calls() {
		if strings.Contains(call, fragment) {
			matched = append(matched, call)
		}
	}
	return matched
}

func TestVeleroDrainPausesEveryScheduleThenWaitsForTheBackupInFlight(t *testing.T) {
	h := newVeleroDrainHarness(t)
	h.write("backups.1", "velero-loop-runtime-crds-backup-20261217060000 InProgress\nvelero-loop-runtime-crds-backup-20261217000000 Completed\n")
	h.write("backups.2", "velero-loop-runtime-crds-backup-20261217060000 InProgress\nvelero-loop-runtime-crds-backup-20261217000000 Completed\n")
	h.write("backups.final", "velero-loop-runtime-crds-backup-20261217060000 Completed\nvelero-loop-runtime-crds-backup-20261217000000 Completed\n")

	out, err := h.run("30")

	if err != nil {
		t.Fatalf("the drain failed: %v\n%s", err, out)
	}
	for _, schedule := range []string{"velero-loop-runtime-crds-backup", "velero-loop-runtime-secrets-backup"} {
		patches := h.callsWith("patch schedules.velero.io " + schedule + " ")
		if len(patches) != 1 || !strings.Contains(patches[0], `{"spec":{"paused":true}}`) {
			t.Errorf("schedule %s was not paused once with spec.paused=true; calls: %v", schedule, h.calls())
		}
	}
	for _, call := range h.calls() {
		if !strings.Contains(call, "--context core") || !strings.Contains(call, "-n velero-system") {
			t.Errorf("a call did not name the core context and the velero-system namespace: %s", call)
		}
	}
	var firstPatch, firstPoll = -1, -1
	for i, call := range h.calls() {
		if firstPatch < 0 && strings.Contains(call, "patch schedules.velero.io") {
			firstPatch = i
		}
		if firstPoll < 0 && strings.Contains(call, "get backups.velero.io") {
			firstPoll = i
		}
	}
	if firstPatch < 0 || firstPoll < firstPatch {
		t.Errorf("the backups were listed before every schedule was paused, so a backup the schedule starts in between is missed: %v", h.calls())
	}
	if polls := len(h.callsWith("get backups.velero.io")); polls < 3 {
		t.Errorf("the drain listed the backups %d times; it must wait until the InProgress one ends (3 polls): %v", polls, h.calls())
	}
}

// A backup Velero has not picked up yet has the phase New, or none at all.
func TestVeleroDrainWaitsForABackupVeleroHasNotStarted(t *testing.T) {
	h := newVeleroDrainHarness(t)
	h.write("backups.1", "velero-loop-runtime-secrets-backup-20261217060000 \n")
	h.write("backups.2", "velero-loop-runtime-secrets-backup-20261217060000 New\n")
	h.write("backups.final", "velero-loop-runtime-secrets-backup-20261217060000 Completed\n")

	out, err := h.run("30")

	if err != nil {
		t.Fatalf("the drain failed: %v\n%s", err, out)
	}
	if polls := len(h.callsWith("get backups.velero.io")); polls < 3 {
		t.Errorf("a backup without a phase or in New did not hold the drain (%d polls): %v", polls, h.calls())
	}
}

// Velero's schedule controller may have read a schedule just before it was paused and
// create its backup a moment later. One empty listing is not enough to let the teardown go.
func TestVeleroDrainLooksAgainBeforeItCallsTheClusterDrained(t *testing.T) {
	h := newVeleroDrainHarness(t)
	h.write("backups.1", "")
	h.write("backups.2", "velero-loop-runtime-argocd-backup-20261217060000 New\n")
	h.write("backups.final", "velero-loop-runtime-argocd-backup-20261217060000 Completed\n")

	out, err := h.run("30")

	if err != nil {
		t.Fatalf("the drain failed: %v\n%s", err, out)
	}
	if polls := len(h.callsWith("get backups.velero.io")); polls < 4 {
		t.Errorf("the drain stopped after %d listings; a backup created right after the first empty one was not waited for: %v", polls, h.calls())
	}
}

// After a crash or a reboot the emulator is empty and no core cluster answers: there is
// nothing to drain, and the teardown must go on.
func TestVeleroDrainLetsTheTeardownGoOnWhenTheCoreClusterDoesNotAnswer(t *testing.T) {
	h := newVeleroDrainHarness(t)
	h.write("unreachable", "")

	out, err := h.run("30")

	if err != nil {
		t.Fatalf("an unreachable core cluster failed the teardown: %v\n%s", err, out)
	}
	if patches := h.callsWith("patch "); len(patches) > 0 {
		t.Errorf("schedules were patched on a cluster that did not answer: %v", patches)
	}
	if !strings.Contains(out, "velero-drain: core does not answer") {
		t.Errorf("the output does not say why nothing was drained:\n%s", out)
	}
}

// A backup that outlives the deadline must not hold the nightly rebuild forever. The
// teardown goes on and names it; the failure alert then reports it as the cut backup it is.
func TestVeleroDrainNamesTheBackupStillRunningAtTheDeadlineAndLetsTheTeardownGoOn(t *testing.T) {
	h := newVeleroDrainHarness(t)
	h.write("backups.final", "velero-loop-runtime-crds-backup-20261217060000 InProgress\n")

	out, err := h.run("2")

	if err != nil {
		t.Fatalf("the drain failed the teardown at its deadline: %v\n%s", err, out)
	}
	want := "velero-drain: still running after 2s, cut by the teardown: velero-loop-runtime-crds-backup-20261217060000"
	if !strings.Contains(out, want) {
		t.Errorf("the output does not name the backup left running; want a line with\n%s\ngot:\n%s", want, out)
	}
}

// The host's own environment names no cluster (the rebuild runs under systemd), so the
// drain reaches the core cluster with the staging kubeconfig and the emulator's EKS token.
func TestVeleroDrainReachesTheCoreClusterThroughTheStagingKubeconfigAndTheEmulator(t *testing.T) {
	h := newVeleroDrainHarness(t)

	out, err := h.run("30")

	if err != nil {
		t.Fatalf("the drain failed: %v\n%s", err, out)
	}
	data, err := os.ReadFile(filepath.Join(h.dir, "environments"))
	if err != nil {
		t.Fatal(err)
	}
	want := "KUBECONFIG=/var/lib/loop-runtime-staging/kubeconfig AWS_CONFIG_FILE=/var/lib/aws-emulator/.aws/emulator/9597/config AWS_ENDPOINT_URL=https://localhost:9597"
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line != want {
			t.Errorf("kubectl ran with %q, want %q", line, want)
		}
	}
}

// `down` drains Velero first, while the emulator still serves the S3 the backups go to.
func TestStagingDownDrainsVeleroBeforeItStopsTheEmulator(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Tasks map[string]struct {
			Cmds []any `yaml:"cmds"`
		} `yaml:"tasks"`
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	down, ok := file.Tasks["down"]
	if !ok {
		t.Fatal("taskfiles/staging.yml has no down task")
	}
	drain, stop := -1, -1
	for i, cmd := range down.Cmds {
		line, _ := cmd.(string)
		if drain < 0 && strings.Contains(line, "infra/staging/velero-drain.sh") {
			drain = i
		}
		if stop < 0 && strings.Contains(line, "systemctl stop") && strings.Contains(line, "aws-emulator.service") {
			stop = i
		}
	}
	if stop < 0 {
		t.Fatalf("task down no longer stops aws-emulator.service: %v", down.Cmds)
	}
	if drain < 0 || drain > stop {
		t.Errorf("task down does not run infra/staging/velero-drain.sh before it stops the emulator (drain at %d, stop at %d): %v", drain, stop, down.Cmds)
	}
}
